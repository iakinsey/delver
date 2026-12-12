package originfrontier

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
)

func TestNativeRetryCodecHeadsReclassificationAndRestart(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	path := filepath.Join(root, "native")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	work := []Work{{URL: "http://same.test/normal", Origin: "http://same.test", Site: "same.test"}, {URL: "http://same.test/repeated", Origin: "http://same.test", Site: "same.test", Repeated: true}, {URL: "http://same.test/retry", Origin: "http://same.test", Site: "same.test", Retry: true, Repeated: true, Extra: `{"attempt":1}`}}
	encoded, err := encodePage(work)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodePage(encoded)
	if err != nil || !reflect.DeepEqual(work, decoded) {
		t.Fatal("retry codec lost provenance", decoded, err)
	}
	pages, err := s.Append(ctx, "mixed", work)
	if err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		b := &SpinePageBackend{Store: s}
		for class := 0; class < priorityClassCount; class++ {
			heads, e := b.ReadyClassHeads(ctx, PageOriginHead{}, 1, BreadthFirst, class)
			if e != nil || len(heads) != 1 || uint64(heads[0].Sequence) != pages[0].Sequence {
				t.Fatal(class, heads, e)
			}
		}
	}
	check()
	if _, err = s.ReclassifyPendingPage(ctx, 0, func(w Work) (bool, bool, error) { return !w.Repeated, false, nil }); err != nil {
		t.Fatal(err)
	}
	check()
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	check()
	frame, err := s.Frame(ctx, pages[0].Sequence)
	if err != nil || !frame.Work[2].Retry || frame.Work[2].Repeated {
		t.Fatal("reclassification lost retry ownership", frame, err)
	}
}
