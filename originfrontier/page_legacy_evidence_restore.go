package originfrontier

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/iakinsey/delver/frontier"
)

// RestoreLegacyEvidence is a paused workspace-operation phase. Destination
// receipts precede the operation cursor, so a lost checkpoint can replay the
// same page without changing detector windows or exemptions.
func (q *PagedQueue) RestoreLegacyEvidence(ctx context.Context, job string, source *frontier.MigrationSource, after string, checkpoint func(string, int64) error) error {
	if source == nil || checkpoint == nil || job == "" || len(job) > 256 {
		return errors.New("owned legacy source and durable evidence checkpoint required")
	}
	reader, err := q.OpenEvidenceRestoreSnapshot(ctx, after)
	if err != nil {
		return err
	}
	defer reader.Close()
	for {
		page, err := reader.NextPage(ctx, 128)
		if err != nil {
			return err
		}
		if len(page.Rows) > 0 {
			identity := fmt.Sprintf("evidence/%x", sha256.Sum256([]byte(page.Cursor)))
			if err = source.RestoreNativeEvidence(ctx, job, identity, page.Rows); err != nil {
				return err
			}
		}
		if err = checkpoint(page.Cursor, int64(page.Scanned)); err != nil {
			return err
		}
		if page.Done {
			return nil
		}
	}
}

// RestoreLegacyTerminals follows delivery restoration. The ordinary legacy
// candidate/outbox ownership takes precedence over historical terminal facts.
func (q *PagedQueue) RestoreLegacyTerminals(ctx context.Context, job string, source *frontier.MigrationSource, after string, checkpoint func(string, int64) error) error {
	if source == nil || checkpoint == nil || job == "" || len(job) > 256 {
		return errors.New("owned legacy source and durable lifecycle checkpoint required")
	}
	reader, err := q.OpenTerminalRestoreSnapshot(ctx, after)
	if err != nil {
		return err
	}
	defer reader.Close()
	for {
		page, err := reader.NextPage(ctx, 128)
		if err != nil {
			return err
		}
		if len(page.Rows) > 0 {
			parents := make([]string, 0, len(page.Rows))
			for _, row := range page.Rows {
				if row.Request.Origin != "" {
					parents = append(parents, row.Request.Origin)
				}
			}
			refs, err := source.RestoreNativeSourceReferences(ctx, parents)
			if err != nil {
				return err
			}
			for n := range page.Rows {
				if id := refs[page.Rows[n].Request.Origin]; id != 0 {
					found := false
					for _, existing := range page.Rows[n].Origins {
						found = found || existing == id
					}
					if !found {
						page.Rows[n].Origins = append(page.Rows[n].Origins, id)
					}
				}
			}
			identity := fmt.Sprintf("terminals/%x", sha256.Sum256([]byte(page.Cursor)))
			if err = source.RestoreNativeTerminals(ctx, job, identity, page.Rows); err != nil {
				return err
			}
		}
		if err = checkpoint(page.Cursor, int64(page.Scanned)); err != nil {
			return err
		}
		if page.Done {
			return nil
		}
	}
}
