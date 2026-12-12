package originfrontier

import (
	"context"
	"errors"
	"testing"

	"github.com/cockroachdb/pebble/v2"
)

func TestSpinePointReadDiagnosticsKeepResultsAndBoundedTags(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(t.TempDir(), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.Append(ctx, "input", []Work{{URL: "https://fixture.test/", Site: "fixture.test", Origin: "https://fixture.test"}}); err != nil {
		t.Fatal(err)
	}
	v, err := s.acquireView()
	if err != nil {
		t.Fatal(err)
	}
	defer v.reader.release()
	raw, closeValue, err := v.reader.Get([]byte("owner"))
	if err != nil || string(raw) != "owner" {
		t.Fatal(string(raw), err)
	}
	closeValue.Close()
	_, _, err = v.reader.Get([]byte("missing/private-location-must-not-appear"))
	if !errors.Is(err, pebble.ErrNotFound) {
		t.Fatal(err)
	}
	out := map[string]int64{}
	s.readDetails.addMetrics(out)
	if out["native_read_6f_count"] != 1 || out["native_read_6f_missing"] != 0 || out["native_read_6d_missing"] != 1 || out["native_read_6d_failed"] != 0 {
		t.Fatal(out)
	}
	other := map[string]int64{"native_read_6d_max_ns": 1 << 60}
	s.readDetails.addMetrics(other)
	if other["native_read_6d_max_ns"] != 1<<60 {
		t.Fatal("maximum was summed", other)
	}
}
