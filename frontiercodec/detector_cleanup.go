package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

var ordinaryDetectorPrefixes = []string{
	"trap/allow/", "trap/blocked/", "trap/band/", "trap/gateway/", "trap/gateway-member/", "trap/evidence-receipt/", "trap/projection-receipt/",
	"repeated/band/", "repeated/bucket/", "repeated/site/", "repeated/page/", "repeated/source/", "repeated/member/", "repeated/coverage/", "repeated/projection/",
	"native/repeated-host-routing/", "native/evidence-outbox/",
	"native/trap-owner-receipt/", "native/trap-owner-state/", "native/trap-owner-effects/",
	"native/repeated-event-receipt/", "native/repeated-source-receipt/",
	// Append namespaces: persisted cleanup cursors store this ordinal.
	"native/gateway-owner/",
	"trap/pattern/", "trap/pattern-hold/", "trap/survey/", "trap/survey-delivery/", "trap/survey-hold/",
	"trap/pattern-reconcile",
}

func detectorRowMatches(row Record, match func(string) bool) (clean []byte, changed bool, err error) {
	if string(row.Key) == "trap/pattern-reconcile" {
		var cursor struct {
			After []byte `json:"after"`
		}
		if err := json.Unmarshal(row.Value, &cursor); err != nil {
			return nil, false, err
		}
		for _, part := range strings.Split(string(cursor.After), "/") {
			if (strings.Contains(part, ".") || net.ParseIP(part) != nil) && match(site.HTTPURL(part)) {
				return nil, true, nil
			}
		}
	}
	for _, part := range strings.Split(string(row.Key), "/") {
		if (strings.Contains(part, ".") || net.ParseIP(part) != nil) && match(site.HTTPURL(part)) {
			return nil, true, nil
		}
	}
	return protection.SanitizeJSON(row.Value, match)
}

// CleanOfflineDetectorMetadata advances a closed experimental detector owner.
// It does not claim URL, queue, report, or backup cleanup. Runtime activation
// remains version-fenced. Classification observations are disposable; pending
// URLs and their ordering are never visited or discarded by this participant.
func (l *Lab) CleanOfflineDetectorMetadata(ctx context.Context, match func(string) bool, verify bool) error {
	if match == nil || l.workerStarted.Load() {
		return errors.New("closed detector owner and immutable matcher required")
	}
	return l.cleanDetectorMetadata(ctx, match, verify)
}
func (l *Lab) cleanDetectorMetadata(ctx context.Context, match func(string) bool, verify bool) error {
	if match == nil {
		return errors.New("immutable detector cleanup matcher required")
	}
	if !verify {
		if err := l.PurgeDetectorFamilies(ctx, match); err != nil {
			return err
		}
	}
	l.manifestMu.Lock()
	owners := append([]Owner(nil), l.manifest.Owners...)
	l.manifestMu.Unlock()
	for _, owner := range owners {
		for _, prefix := range ordinaryDetectorPrefixes {
			var after []byte
			for {
				if err := ctx.Err(); err != nil {
					return err
				}
				var rows []Record
				if err := l.WithReadView(ctx, owner, func(r Reader) error { var err error; rows, err = r.Scan(ctx, []byte(prefix), after, 64); return err }); err != nil {
					return err
				}
				for _, row := range rows {
					clean, changed, err := detectorRowMatches(row, match)
					if err != nil {
						return err
					}
					if !changed {
						continue
					}
					if verify {
						return errors.New("blocked reference remains in detector metadata")
					}
					if strings.HasPrefix(prefix, "repeated/") || strings.HasPrefix(prefix, "native/") || strings.HasPrefix(prefix, "trap/pattern") {
						clean = nil
					}
					changes := []Mutation{{Record: Record{row.Key, clean}, Delete: clean == nil}}
					if prefix == "repeated/site/" {
						key := []byte("native/repeated-host-routing/" + strings.TrimPrefix(string(row.Key), prefix))
						changes = append(changes, Mutation{Record: Record{Key: key}, Delete: true})
					}
					err = func() error {
						unlock := l.lockScopedEvidence(checkedOperation{Parts: []ShardOperation{{Owner: owner, Mutations: changes}}})
						defer unlock()
						return l.withPhysicalOwner(owner, func(e Engine) error {
							current, err := e.Get(ctx, row.Key)
							if errors.Is(err, ErrNotFound) {
								return nil
							}
							if err != nil {
								return err
							}
							if !bytes.Equal(current, row.Value) {
								return ErrReadChanged
							}
							return e.Commit(ctx, changes)
						})
					}()
					if err != nil {
						return err
					}
				}
				protection.CleanupScanned(ctx, int64(len(rows)))
				if len(rows) < 64 {
					break
				}
				after = append(after[:0], rows[len(rows)-1].Key...)
			}
		}
		if verify {
			var after []byte
			for {
				var rows []Record
				if err := l.WithReadView(ctx, owner, func(r Reader) error {
					var err error
					rows, err = r.Scan(ctx, []byte("native/family-directory/"), after, 64)
					return err
				}); err != nil {
					return err
				}
				for _, row := range rows {
					var key string
					if err := json.Unmarshal(row.Value, &key); err != nil {
						return err
					}
					if err := l.WithReadView(ctx, owner, func(r Reader) error {
						raw, _, err := (FamilyParts{evidenceReaderEngine{r}}).Load(ctx, key)
						if errors.Is(err, ErrNotFound) {
							return nil
						}
						if err != nil {
							return err
						}
						_, changed, err := protection.SanitizeJSON(raw, match)
						if err != nil {
							return err
						}
						if changed {
							return errors.New("blocked reference remains in detector family")
						}
						return nil
					}); err != nil {
						return err
					}
					_, matched, _, err := l.retiredFamilyMatches(ctx, owner, key, match)
					if err != nil {
						return err
					}
					if matched {
						return errors.New("blocked reference remains in retired detector family")
					}
				}
				if len(rows) < 64 {
					break
				}
				after = append(after[:0], rows[len(rows)-1].Key...)
			}
		}
	}
	return ctx.Err()
}
