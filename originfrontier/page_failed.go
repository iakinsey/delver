package originfrontier

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
)

const pageFailedSchema = `CREATE TABLE IF NOT EXISTS page_failed(sequence INTEGER NOT NULL,slot INTEGER NOT NULL,message_id TEXT NOT NULL,work BLOB NOT NULL,outputs BLOB,attempts INTEGER NOT NULL,PRIMARY KEY(sequence,slot));`

func (p *PageEvents) FailDelivery(ctx context.Context, sequence int64, slot int, messageID string, work Work, attempts int) error {
	if sequence < 1 || slot < 0 || slot >= 128 || attempts < 1 || messageID == "" {
		return errors.New("invalid terminal page delivery")
	}
	work.LastError = "delivery failed"
	work.QueueAttempts = attempts
	raw, err := json.Marshal(work)
	if err != nil {
		return err
	}
	if len(raw) > maximumPageEventBytes {
		return errors.New("failed page metadata exceeds byte limit")
	}
	refs := append([]string{work.URL, work.Source, work.Scope}, nativeMetadataURLs(work.Extra)...)
	states, e := p.FrameDeliveries(ctx, sequence)
	if e != nil {
		return e
	}
	state := states[slot]
	if state.MessageID != "" && state.MessageID != messageID {
		return errors.New("terminal outbox identity conflict")
	}
	var cleanOutputs []types.Message
	for _, out := range state.Outputs {
		clean, e := p.policy.SanitizePayload(out.Message)
		if e != nil {
			return e
		}
		if clean == nil && len(out.Message) > 0 {
			continue
		}
		out.Message = clean
		cleanOutputs = append(cleanOutputs, out)
		refs = append(refs, protection.PayloadURLs(clean)...)
	}
	var outputData []byte
	if state.Saved {
		outputData, err = json.Marshal(cleanOutputs)
		if err != nil {
			return err
		}
	}

	return p.policy.GuardMany(refs, func() error {
		return p.transact(ctx, func(tx *sql.Tx) error {
			var mask []byte
			if e := tx.QueryRowContext(ctx, "SELECT completed FROM page_events WHERE sequence=?", sequence).Scan(&mask); e != nil {
				return e
			}
			if len(mask) != 16 {
				return errors.New("invalid completion bitmap")
			}
			var bits [16]byte
			copy(bits[:], mask)
			if pageSlotDone(bits, slot) {
				return errors.New("terminal page slot already completed")
			}
			var outputs []byte
			var stored string
			e := tx.QueryRowContext(ctx, "SELECT message_id,outputs FROM page_deliveries WHERE sequence=? AND slot=?", sequence, slot).Scan(&stored, &outputs)
			if e != nil && !errors.Is(e, sql.ErrNoRows) {
				return e
			}
			if e == nil && stored != messageID {
				return errors.New("terminal outbox identity conflict")
			}
			if _, e = tx.ExecContext(ctx, "INSERT INTO page_failed(sequence,slot,message_id,work,outputs,attempts) VALUES(?,?,?,?,?,?)", sequence, slot, messageID, raw, outputData, attempts); e != nil {
				return e
			}
			var all bool
			return finishPageSlots(ctx, tx, sequence, []int{slot}, true, &all)
		})
	})
}
func (p *PageEvents) Failed(ctx context.Context, offset, limit int) ([]queue.FailedRecord, error) {
	if offset < 0 || limit < 1 || limit > 200 {
		return nil, errors.New("invalid failed page bounds")
	}
	out := []queue.FailedRecord{}
	err := p.view(ctx, func(tx *sql.Tx) error {
		rows, e := tx.QueryContext(ctx, "SELECT sequence,slot,message_id,attempts FROM page_failed ORDER BY sequence,slot LIMIT ? OFFSET ?", limit, offset)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var seq int64
			var slot, attempts int
			var id string
			if e = rows.Scan(&seq, &slot, &id, &attempts); e != nil {
				return e
			}
			out = append(out, queue.FailedRecord{ID: fmt.Sprintf("%d:%d", seq, slot), MessageID: id, Attempts: attempts, State: "failed", Error: "delivery failed"})
		}
		return rows.Err()
	})
	return out, err
}

func (p *PageEvents) RecoverFailed(ctx context.Context, sequence int64, slot int, recrawl bool) error {
	var raw, outputs []byte
	var messageID string
	err := p.view(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT message_id,work,outputs FROM page_failed WHERE sequence=? AND slot=?", sequence, slot).Scan(&messageID, &raw, &outputs)
	})
	if err != nil {
		return err
	}
	var work Work
	if err = json.Unmarshal(raw, &work); err != nil {
		return err
	}
	clean, drop, _, err := cleanStoredRequest(StoredRequest{Work: work}, func(uri string) bool { return pageBlockedURL(p.policy, uri) })
	if err != nil {
		return err
	}
	if drop {
		return protection.ErrBlocked
	}
	work = clean.Work
	work.ID = 0
	work.QueueAttempts = 0
	work.LastError = ""
	work.MessageID = messageID
	if recrawl {
		work.MessageID = string(types.NewV4())
		work.RequestID = string(types.NewV4())
		outputs = nil
	}
	var saved []types.Message
	if outputs != nil {
		if err = json.Unmarshal(outputs, &saved); err != nil {
			return err
		}
	}
	refs := append([]string{work.URL, work.Source, work.Scope}, nativeMetadataURLs(work.Extra)...)
	for i, out := range saved {
		b, e := p.policy.SanitizePayload(out.Message)
		if e != nil {
			return e
		}
		if b == nil && len(out.Message) > 0 {
			return protection.ErrBlocked
		}
		saved[i].Message = b
		refs = append(refs, protection.PayloadURLs(b)...)
	}
	var savedRaw []byte
	if outputs != nil {
		savedRaw, err = json.Marshal(saved)
		if err != nil {
			return err
		}
	}
	payload, err := encodePage([]Work{work})
	if err != nil {
		return err
	}
	digest := sha256.Sum256(payload)
	identity := fmt.Sprintf("recover-%d-%d-%x", sequence, slot, digest[:12])
	return p.policy.GuardMany(refs, func() error {
		return p.transact(ctx, func(tx *sql.Tx) error {
			var current []byte
			if e := tx.QueryRowContext(ctx, "SELECT work FROM page_failed WHERE sequence=? AND slot=? AND message_id=?", sequence, slot, messageID).Scan(&current); e != nil {
				return e
			}
			if !bytes.Equal(current, raw) {
				return protection.ErrChanged
			}
			var next int64
			if e := tx.QueryRowContext(ctx, "INSERT INTO page_events(identity,digest,payload) VALUES(?,?,?) RETURNING sequence", identity, digest[:], payload).Scan(&next); e != nil {
				return e
			}
			if e := addPageOrigins(ctx, tx, next, []Work{work}, [16]byte{}); e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, "INSERT INTO page_deliveries(sequence,slot,message_id,outputs,attempts) VALUES(?,0,?,?,0)", next, work.MessageID, savedRaw); e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, "DELETE FROM page_failed WHERE sequence=? AND slot=?", sequence, slot); e != nil {
				return e
			}
			_, e := tx.ExecContext(ctx, "UPDATE page_totals SET pending=pending+1,failed=failed-1 WHERE id=1")
			return e
		})
	})
}

func (p *PageEvents) CleanupFailed(ctx context.Context, afterSequence int64, afterSlot int, match func(string) bool, remove bool) (sequence int64, slot int, scanned int, done bool, err error) {
	sequence, slot = afterSequence, afterSlot
	if match == nil {
		err = errors.New("failed cleanup matcher required")
		return
	}
	apply := func(tx *sql.Tx) error {
		rows, e := tx.QueryContext(ctx, "SELECT sequence,slot FROM page_failed WHERE (sequence,slot)>(?,?) ORDER BY sequence,slot LIMIT 128", afterSequence, afterSlot)
		if e != nil {
			return e
		}
		type key struct {
			sequence int64
			slot     int
		}
		keys := []key{}
		for rows.Next() {
			var k key
			if e = rows.Scan(&k.sequence, &k.slot); e != nil {
				break
			}
			keys = append(keys, k)
		}
		if e == nil {
			e = rows.Err()
		}
		rows.Close()
		if e != nil {
			return e
		}
		done = len(keys) < 128
		for _, k := range keys {
			var raw, outputs []byte
			if e = tx.QueryRowContext(ctx, "SELECT work,outputs FROM page_failed WHERE sequence=? AND slot=?", k.sequence, k.slot).Scan(&raw, &outputs); e != nil {
				return e
			}
			if len(raw) > maximumPageEventBytes || len(outputs) > maximumPageEventBytes {
				return errors.New("oversized failed page record")
			}
			var row StoredRequest
			if e = json.Unmarshal(raw, &row.Work); e != nil {
				return e
			}
			row.Saved = outputs != nil
			if row.Saved {
				if e = json.Unmarshal(outputs, &row.Outputs); e != nil {
					return e
				}
			}
			clean, drop, changed, e := cleanStoredRequest(row, match)
			if e != nil {
				return e
			}
			scanned++
			if drop || changed {
				if !remove {
					return errors.New("matching failed page record remains")
				}
				if drop {
					if _, e = tx.ExecContext(ctx, "DELETE FROM page_failed WHERE sequence=? AND slot=?", k.sequence, k.slot); e != nil {
						return e
					}
					if _, e = tx.ExecContext(ctx, "UPDATE page_totals SET failed=failed-1,purged=purged+1 WHERE id=1"); e != nil {
						return e
					}
				} else {
					raw, e = json.Marshal(clean.Work)
					if e != nil {
						return e
					}
					outputs = nil
					if clean.Saved {
						outputs, e = json.Marshal(clean.Outputs)
						if e != nil {
							return e
						}
					}
					if _, e = tx.ExecContext(ctx, "UPDATE page_failed SET work=?,outputs=? WHERE sequence=? AND slot=?", raw, outputs, k.sequence, k.slot); e != nil {
						return e
					}
				}
			}
			sequence, slot = k.sequence, k.slot
		}
		return nil
	}
	if remove {
		err = p.transact(ctx, apply)
	} else {
		err = p.view(ctx, apply)
	}
	if err != nil {
		sequence, slot = afterSequence, afterSlot
		scanned = 0
		done = false
	}
	return
}
