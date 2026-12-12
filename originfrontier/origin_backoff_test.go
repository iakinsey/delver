package originfrontier

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func TestOriginOutcomeCooldownIsDurableBoundedAndOriginScoped(t *testing.T) {
	s, _, _ := originTestStore(t)
	ctx := context.Background()
	b := OriginBackoff{Failures: 2, Base: time.Second, Maximum: 4 * time.Second}
	save := func(path, class string, code int) (Work, int64) {
		t.Helper()
		rows, err := s.Offer(ctx, []Work{{URL: "http://a.fixture.test/" + path, Origin: "http://a.fixture.test", Site: "fixture.test"}})
		if err != nil {
			t.Fatal(err)
		}
		w := rows[0]
		r := message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: w.URL}, FailureClass: class, HTTPCode: code}
		if class != "" {
			r.Error = "synthetic failure"
		}
		out, err := types.NewMessage(r, types.FetcherResponseType)
		if err != nil {
			t.Fatal(err)
		}
		until, err := s.saveOutcome(ctx, w.ID, w.MessageID, []types.Message{out}, &b)
		if err != nil {
			t.Fatal(err)
		}
		// Queue replay must not count a stored response a second time.
		if _, err = s.saveOutcome(ctx, w.ID, w.MessageID, []types.Message{out}, &b); err != nil {
			t.Fatal(err)
		}
		return w, until
	}
	_, first := save("one", "timeout", 0)
	if first != 0 {
		t.Fatal("premature cooldown", first)
	}
	_, second := save("two", "connection", 0)
	if d := time.Until(time.Unix(0, second)); d <= 0 || d > time.Second {
		t.Fatal("invalid cooldown", d)
	}
	// A ready sibling in the same canonical site must remain selectable.
	rows, err := s.Offer(ctx, []Work{{URL: "http://b.fixture.test/", Origin: "http://b.fixture.test", Site: "fixture.test"}})
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	for _, mode := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive} {
		heads, e := s.Heads(ctx, mode, 128, time.Now())
		if e != nil || len(heads) != 1 || heads[0].Origin != "http://b.fixture.test" {
			t.Fatal(mode, heads, e)
		}
	}
	var failures int
	var persisted int64
	if err = s.read.QueryRow("SELECT failures,not_before FROM origins WHERE origin=?", "http://a.fixture.test").Scan(&failures, &persisted); err != nil || failures != 2 || persisted != second {
		t.Fatal(failures, persisted, err)
	}
	for i := 0; i < 7; i++ {
		_, until := save(fmt.Sprint(i), "http_429", 429)
		if d := time.Until(time.Unix(0, until)); d <= 0 || d > b.Maximum {
			t.Fatal("unbounded cooldown", d)
		}
	}
	if err = s.wakeReadyOrigins(ctx, time.Now().Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	heads, err := s.Heads(ctx, BreadthFirst, 128, time.Now())
	if err != nil || len(heads) != 2 {
		t.Fatal(heads, err)
	}
	_, until := save("healthy", "", 200)
	if until != 0 {
		t.Fatal("success did not reset cooldown")
	}
	if err = s.read.QueryRow("SELECT failures FROM origins WHERE origin=?", "http://a.fixture.test").Scan(&failures); err != nil || failures != 0 {
		t.Fatal(failures, err)
	}
}

func TestOriginOutcomeLocalFailuresDoNotPenalizeDestination(t *testing.T) {
	s, _, _ := originTestStore(t)
	ctx := context.Background()
	b := OriginBackoff{Failures: 1, Base: time.Second, Maximum: time.Minute}
	for i, class := range []string{"storage", "cancelled", "policy", "excluded"} {
		w, err := s.Offer(ctx, []Work{{URL: fmt.Sprintf("http://fixture.test/%d", i), Origin: "http://fixture.test", Site: "fixture.test"}})
		if err != nil {
			t.Fatal(err)
		}
		out, err := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: w[0].URL}, FailureClass: class, Error: "synthetic"}, types.FetcherResponseType)
		if err != nil {
			t.Fatal(err)
		}
		until, err := s.saveOutcome(ctx, w[0].ID, w[0].MessageID, []types.Message{out}, &b)
		if err != nil || until != 0 {
			t.Fatal(class, until, err)
		}
	}
	var failures int
	if err := s.read.QueryRow("SELECT failures FROM origins WHERE origin=?", "http://fixture.test").Scan(&failures); err != nil || failures != 0 {
		t.Fatal(failures, err)
	}
}
