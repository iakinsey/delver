package originfrontier

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/report"
)

// Legacy SQL retained hashes without URL strings. Authoritative primary rows
// supply exact identities without changing legacy known/visited accounting.
func (s *SpineStore) hydrateMigrationURIs(ctx context.Context, uris []string) error {
	return s.hydrateMigrationScheduling(ctx, uris, nil)
}

func (s *SpineStore) hydrateMigrationScheduling(ctx context.Context, uris []string, terminals map[string]bool) error {
	if len(uris) < 1 || len(uris) > 128 {
		return errors.New("bounded URI hydration required")
	}
	return s.policy.GuardMany(uris, func() error {
		return s.submit(ctx, spineRequest{apply: func(view *spineView, batch *pebble.Batch) error {
			changed := false
			for _, rawURI := range uris {
				uri, host, err := report.Normalize(rawURI)
				if err != nil {
					return err
				}
				key := nativeURLKey(uri)
				raw, err := s.preparedURLValue(view, key)
				if err != nil {
					return err
				}
				if len(raw) == 0 {
					if terminals[uri] {
						return errors.New("terminal migration requires its report receipt to be reconciled first")
					}
					continue
				}
				var receipt nativeURLReceipt
				if err = json.Unmarshal(raw, &receipt); err != nil {
					return err
				}
				if receipt.Host != host || receipt.URI != "" && receipt.URI != uri {
					return errors.New("migration URL receipt identity mismatch")
				}
				if receipt.URI == uri && (!terminals[uri] || receipt.TerminalSeen) {
					continue
				}
				if terminals[uri] {
					if err = s.requirePreparedFormat(view, batch, 26); err != nil {
						return err
					}
					receipt.TerminalSeen = true
				}
				receipt.URI = uri
				raw, err = json.Marshal(receipt)
				if err != nil {
					return err
				}
				if err = preparedURLSet(view, batch, key, raw); err != nil {
					return err
				}
				changed = true
			}
			if !changed {
				return errSpineAlreadyCommitted
			}
			return s.requireFormat(batch, 9)
		}}).err
	})
}
