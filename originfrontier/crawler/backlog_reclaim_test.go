package crawler

import (
	"context"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/types/message"
)

func TestBacklogManualReclaimPreservesPrimaryAndStaging(t *testing.T) {
	ctx := context.Background()
	params := frontier.StoreParams{Path: t.TempDir()}
	store, err := frontier.OpenStore(params)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Admit(ctx, message.FetcherRequest{URI: "https://pending.test/"}); err != nil {
		t.Fatal(err)
	}
	if err = store.StageDiscovery(ctx, "delivery", []message.FetcherRequest{{URI: "https://staged.test/"}}); err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	source, err := frontier.OpenMigrationSource(params)
	if err != nil {
		t.Fatal(err)
	}
	resource := &backlogResource{source: source}
	defer resource.Close()
	before, err := source.Counts()
	if err != nil {
		t.Fatal(err)
	}
	stats, present, err := resource.ReclaimLegacy(ctx)
	if err != nil || !present || stats.Passes != 1 {
		t.Fatal(stats, present, err)
	}
	after, err := source.Counts()
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range before {
		if after[key] != value {
			t.Fatalf("%s changed: %d -> %d", key, value, after[key])
		}
	}
	primary, err := source.ReadPrimaryMigrationPage(ctx, "", 128)
	if err != nil || len(primary.Records) != 1 {
		t.Fatal(primary, err)
	}
	staged, err := source.ReadStagedMigrationPage(ctx, "", 128)
	if err != nil || len(staged.Entries) != 1 {
		t.Fatal(staged, err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err = resource.ReclaimLegacy(cancelled); err == nil {
		t.Fatal("cancelled reclamation reported success")
	}
	if _, present, err = (&backlogResource{}).ReclaimLegacy(ctx); present || err != nil {
		t.Fatal(present, err)
	}
}
