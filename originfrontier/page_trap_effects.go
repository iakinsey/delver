package originfrontier

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/iakinsey/delver/site"
	"strings"
	"time"

	codec "github.com/iakinsey/delver/frontiercodec"
)

// One existing maintenance turn transfers one durable site assessment. The
// source wrapper is marked only after the destination commits or honors its
// override. Changed/deleted source chunks cannot be recreated by a late ack.
func (q *PagedQueue) ProcessTrapMaintenance(ctx context.Context) (bool, error) {
	settings := q.options.Traps
	if settings == nil || !settings.Enabled {
		return false, nil
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		return false, err
	}
	if settings.Expanded.Enabled {
		for _, source := range sources {
			ready, e := source.Store.buildPatternGroupsPass(ctx)
			if e != nil {
				return false, e
			}
			if !ready {
				return true, nil
			}
			worked, e := source.Store.reconcilePatternHoldsPass(ctx, *settings)
			if e != nil {
				return false, e
			}
			if worked {
				return true, nil
			}
		}
	}
	at := time.Now()
	defer func() {
		if c := q.controller.Load(); c != nil {
			c.Measure("frontier_trap_decisions", time.Since(at))
		}
	}()
	prefix := []byte("native/trap-owner-effects/")
	turn := q.trapTurn.Add(1) - 1
	for visit := 0; visit < len(sources); visit++ {
		node := (int(turn%uint64(len(sources))) + visit) % len(sources)
		s := sources[node].Store
		view, err := s.acquireSpineView(true)
		if err != nil {
			return false, err
		}
		var after []byte
		if cursor := q.trapAfter[node].Load(); cursor != nil {
			after = []byte(*cursor)
		}
		rows, err := (spineEvidenceReader{store: s, view: view}).Scan(ctx, prefix, after, 1)
		if err == nil && len(rows) == 0 && len(after) > 0 {
			rows, err = (spineEvidenceReader{store: s, view: view}).Scan(ctx, prefix, nil, 1)
		}
		view.reader.release()
		if err != nil {
			return false, err
		}
		if len(rows) == 0 {
			continue
		}
		row := rows[0]
		parts := strings.Split(string(row.Key[len(prefix):]), "/")
		if len(parts) != 3 {
			return false, errors.New("invalid trap decision source key")
		}
		identity, decodeErr := hex.DecodeString(parts[0])
		if decodeErr != nil || len(identity) != 12 || int(q.options.Layout.Owners[TrapFamilyBucket(parts[0])]) != node {
			return false, ErrFenced
		}
		hint := string(row.Key)
		q.trapAfter[node].Store(&hint)
		var effects codec.TrapOwnerEffects
		if err := json.Unmarshal(row.Value, &effects); err != nil {
			return false, err
		}
		if len(effects.Decisions) > 16 {
			return false, errors.New("trap decision chunk exceeds bound")
		}
		selected := -1
		for i, decision := range effects.Decisions {
			if !decision.Completed {
				selected = i
				break
			}
		}
		if selected >= 0 {
			decision := effects.Decisions[selected]
			if decision.URI == "" || decision.URI != site.HTTPURL(decision.Decision.Site) {
				return false, errors.New("trap decision lost its location")
			}
			if codec.TrapOwnerEpoch(decision.Decision.Settings) == codec.TrapOwnerEpoch(*settings) {
				if _, err := q.ApplyTrapSiteDecision(ctx, decision.Decision); err != nil {
					return false, err
				}
			}
			effects.Decisions[selected].Completed = true
		}
		done := true
		for _, decision := range effects.Decisions {
			done = done && decision.Completed
		}
		ack := false
		err = s.submitCompactCleanup(ctx, func(view *spineView) ([]codec.Mutation, error) {
			current, err := (spineEvidenceReader{store: s, view: view}).Get(ctx, row.Key)
			if errors.Is(err, codec.ErrNotFound) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			if !bytes.Equal(current, row.Value) {
				return nil, nil
			}
			mutation := codec.Mutation{Record: codec.Record{Key: row.Key}, Delete: done}
			if !done {
				value, err := json.Marshal(effects)
				if err != nil {
					return nil, err
				}
				mutation.Value = value
			}
			ack = true
			return []codec.Mutation{mutation}, nil
		})
		if err == nil && ack {
			q.signalReports()
		}
		return ack, err
	}
	return false, nil
}
