package frontier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
)

// The legacy format represents multiple discovery sources as separate ordinary
// staging entries. Expand administrative provenance back into that format so
// an older binary needs no new decoder or side index to retain normal priority
// and all source IDs. Each existing staging transaction stays bounded to128.
func (s *MigrationSource) stageNativeProvenance(ctx context.Context, job, batch string, input []NativePendingRestore) ([]bool, error) {
	raw, e := json.Marshal(input)
	if e != nil || len(raw) > 4<<20 {
		return nil, errors.New("pending provenance exceeds bounded metadata size")
	}
	type expanded struct {
		input int
		entry NativePendingRestore
	}
	rows := make([]expanded, 0, len(input))
	bytes := 0
	e = s.store.view(func(tx *badger.Txn) error {
		for n, entry := range input {
			if e := ctx.Err(); e != nil {
				return e
			}
			if len(entry.Origins) > 128 {
				return errors.New("native source provenance exceeds supported bound")
			}
			origins := []string{}
			seen := map[string]bool{}
			add := func(origin string) {
				if !seen[origin] {
					seen[origin] = true
					origins = append(origins, origin)
				}
			}
			if entry.NormalPinned {
				add("")
			}
			if entry.Request.Origin != "" || len(entry.Origins) == 0 {
				add(entry.Request.Origin)
			}
			for _, id := range entry.Origins {
				if id < 1 {
					return errors.New("invalid native source identity")
				}
				var source repeatedPage
				if e := repeatedRead(tx, fmt.Sprintf("repeated/source/%020d", id), &source); e != nil {
					return fmt.Errorf("native source mapping unavailable: %w", e)
				}
				if source.ID != id || source.URI == "" {
					return errors.New("native source mapping identity mismatch")
				}
				uri, e := Normalize(source.URI, "")
				if e != nil || uri != source.URI {
					return errors.New("native source mapping requires a canonical location")
				}
				if errors.Is(s.store.policy.Check(uri), protection.ErrBlocked) {
					continue
				}
				add(uri)
			}
			if len(origins) == 0 {
				add("")
			}
			for _, origin := range origins {
				next := NativePendingRestore{Request: entry.Request, ReadyAt: entry.ReadyAt}
				next.Request.Origin = origin
				bytes += len(next.Request.URI) + len(origin) + len(next.Request.ScopeRoot) + 256
				if bytes > 4<<20 {
					return errors.New("expanded pending provenance exceeds metadata bound")
				}
				rows = append(rows, expanded{n, next})
			}
		}
		return nil
	})
	if e != nil {
		return nil, e
	}
	retire := make([]bool, len(input))
	for n := range retire {
		retire[n] = true
	}
	for start := 0; start < len(rows); start += 128 {
		end := min(start+128, len(rows))
		part := make([]NativePendingRestore, 0, end-start)
		for _, row := range rows[start:end] {
			part = append(part, row.entry)
		}
		result, e := s.StageNativePending(ctx, job, fmt.Sprintf("%s/provenance-%d", batch, start/128), part)
		if e != nil {
			return nil, e
		}
		for offset, allowed := range result {
			retire[rows[start+offset].input] = retire[rows[start+offset].input] && allowed
		}
	}
	return retire, nil
}
