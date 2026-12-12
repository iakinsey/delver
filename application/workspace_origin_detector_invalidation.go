package application

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
)

func applyOriginDetectorInvalidation(ctx context.Context, ledger *report.Store, owner interface {
	ImportLegacyDetectorRecord(context.Context, string, frontier.ReplayDetectorRecord) error
}, operation string, row frontier.ReplayDetectorRecord, configured *repetition.Settings) error {
	settings := repetition.Default()
	if configured != nil {
		settings = *configured
	}
	epoch := repetition.SettingsEpoch(settings)
	identity := fmt.Sprintf("migration-invalidation/%x", sha256.Sum256([]byte(operation+"\x00"+row.Key)))
	// Existing site records encode an empty, known routing result. They let
	// pending work recover normal priority without inventing normal provenance.
	for _, canonical := range row.InvalidatedSites {
		if canonical == "" || site.Key(site.HTTPURL(canonical)) != canonical {
			return fmt.Errorf("invalid migration routing identity")
		}
		state := repetition.SiteState{Host: repetition.Host{Site: canonical, Epoch: epoch}}
		raw, err := json.Marshal(state)
		if err != nil {
			return err
		}
		if err = owner.ImportLegacyDetectorRecord(ctx, identity, frontier.ReplayDetectorRecord{Key: "repeated/site/" + canonical, Value: raw}); err != nil {
			return err
		}
	}
	updates := []repetition.Update{}
	if strings.HasPrefix(row.Key, "repeated/family/") {
		updates = append(updates, repetition.Update{Epoch: epoch, Families: []repetition.Family{{ID: strings.TrimPrefix(row.Key, "repeated/family/"), Epoch: epoch}}})
	}
	for _, host := range row.InvalidatedHosts {
		updates = append(updates, repetition.Update{Epoch: epoch, Host: &repetition.Host{Host: host, Site: site.Key(site.HTTPURL(host)), Epoch: epoch}})
	}
	for start := 0; start < len(updates); start += 128 {
		end := min(start+128, len(updates))
		for n := start; n < end; n++ {
			updates[n].Revision = int64(n + 1)
		}
		if _, err := ledger.ApplyRepeatedSource(ctx, identity, int64(start), int64(end), updates[start:end]); err != nil {
			return err
		}
	}
	return nil
}
