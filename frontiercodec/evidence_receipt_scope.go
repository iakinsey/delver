package frontiercodec

import (
	"context"
	"errors"

	"github.com/iakinsey/delver/frontier"
)

// Only a pristine legacy fixture may be stamped automatically. Production
// capture inputs have no native evidence receipts; failed experimental runs may
// contain the old identities and must not silently append duplicate evidence.
func (l *Lab) requireEvidenceReceiptScope(ctx context.Context, evidence *frontier.Store) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.manifestMu.Lock()
	defer l.manifestMu.Unlock()
	if l.manifest.EvidenceReceiptScope == evidenceReceiptScope {
		return nil
	}
	if l.manifest.EvidenceReceiptScope != "" {
		return errors.New("unsupported native evidence receipt scope")
	}
	if evidence == nil {
		return errors.New("legacy native receipt scope requires its evidence owner")
	}
	found, err := evidence.HasEvidenceReceipts(ctx)
	if err != nil {
		return err
	}
	if found {
		return errors.New("legacy native evidence receipts require explicit reconciliation; restore a pristine fixture")
	}
	next := l.manifest
	next.EvidenceReceiptScope = evidenceReceiptScope
	if err = WriteManifest(l.root, next); err != nil {
		l.fenced.Store(true)
		return err
	}
	l.setManifestLocked(next)
	return nil
}
