package frontiercodec

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/message"
)

func TestNativeTrapFilledOriginReleasesCapacityWithoutDiscardingURLs(t *testing.T) {
	s := workerStoreFixture(t, 4, 128, 128)
	ctx := context.Background()
	params := frontier.StoreParams{Path: filepath.Join(t.TempDir(), "evidence"), Traps: func() *trap.Settings { p := trap.Default(); return &p }()}
	evidence, err := frontier.OpenStore(params)
	if err != nil {
		t.Fatal(err)
	}
	defer evidence.Close()
	evidence.SetProtection(s.policy)
	evidence.EnableEvidenceOwner()
	s.evidence = evidence
	for i := 0; i < 128; i++ {
		if err = s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("https://trap0.test/page/%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	signature := make([]uint64, 64)
	for i := range signature {
		signature[i] = uint64(i + 1)
	}
	for page := 0; page < 20; page++ {
		for member := 0; member < 3; member++ {
			_, err = evidence.ObserveTrap(ctx, trap.Observation{URI: fmt.Sprintf("https://trap%d.test/observation/%d", member, page), Site: fmt.Sprintf("trap%d.test", member), Signature: signature, Patterns: []uint64{1, 2, 3, 4}, Targets: []uint64{uint64(page*100 + member*4 + 1), uint64(page*100 + member*4 + 2), uint64(page*100 + member*4 + 3), uint64(page*100 + member*4 + 4)}, Destinations: []string{"trap0.test", "trap1.test", "trap2.test"}, Links: 12, Tokens: 20, CrossSiteLinks: 1})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	blocked, err := evidence.EvidenceTrapExcluded(ctx, "https://trap0.test/")
	if err != nil || !blocked {
		t.Fatal("controlled trap did not qualify", blocked, err)
	}
	if err = s.StageDiscovery(ctx, "unrelated", []message.FetcherRequest{{URI: "https://unrelated.test/"}}); err != nil {
		t.Fatal(err)
	}
	page, err := s.ScanCandidates(ctx, "breadth_first", frontier.ScanCursor{}, 128)
	if err != nil || len(page.Trapped) == 0 {
		t.Fatal("trapped head missing", page, err)
	}
	if err = s.ParkOriginTraps(ctx, page.Trapped); err != nil {
		t.Fatal(err)
	}
	counts, err := s.Counts()
	if err != nil || counts["trap_parked"] != 128 || counts["pending_and_active"] != 0 || counts["current_retained_records"] != 128 {
		t.Fatal("parking lost records or retained capacity", counts, err)
	}
	if err = s.ParkOriginTraps(ctx, page.Trapped); err != nil {
		t.Fatal("parking replay", err)
	}
	for i := 0; i < 12; i++ {
		if _, err = s.DrainDiscovery(ctx, 128); err != nil {
			t.Fatal(err)
		}
	}
	_, _, found, err := s.lookup(ctx, "https://unrelated.test/")
	if err != nil || !found {
		t.Fatal("trapped frontier stalled unrelated work", found, err)
	}
	counts, err = s.Counts()
	if err != nil || counts["current_retained_records"] != 129 {
		t.Fatal("trapped work discarded", counts, err)
	}
	if err = s.RestoreTrap(ctx, "trap0.test"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 16; i++ {
		if err = s.DrainParked(ctx, 128); err != nil {
			t.Fatal(err)
		}
	}
	counts, err = s.Counts()
	if err != nil || counts["pending_and_active"] != 128 || counts["trap_parked"] != 1 || counts["current_retained_records"] != 129 {
		t.Fatal("restoration lost state or exceeded capacity", counts, err)
	}

}
