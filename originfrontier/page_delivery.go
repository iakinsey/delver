package originfrontier

// Only admitted deliveries have outbox rows. Cold discovered URLs remain in
// immutable page payloads; completion is a bit, not a promoted request row.
import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
)

const pageDeliverySchema = `CREATE TABLE IF NOT EXISTS page_deliveries(sequence INTEGER NOT NULL,slot INTEGER NOT NULL,message_id TEXT NOT NULL,outputs BLOB,attempts INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(sequence,slot));`

func (p *PageEvents) SaveDelivery(ctx context.Context, sequence int64, slot int, messageID string, outputs []types.Message) error {
	if sequence < 1 || slot < 0 || slot >= 128 || messageID == "" || len(nativeMetadataURLs(messageID)) > 0 {
		return errors.New("invalid page delivery identity")
	}
	clean := make([]types.Message, 0, len(outputs))
	refs := []string{}
	for _, out := range outputs {
		if out.MessageType != types.FetcherResponseType {
			return errors.New("page outbox accepts fetch-response metadata only")
		}
		raw, err := p.policy.SanitizePayload(out.Message)
		if err != nil {
			return err
		}
		if raw == nil && len(out.Message) > 0 {
			continue
		}
		out.Message = raw
		clean = append(clean, out)
		refs = append(refs, protection.PayloadURLs(raw)...)
	}
	raw, err := json.Marshal(clean)
	if err != nil {
		return err
	}
	if len(raw) > maximumPageEventBytes {
		return errors.New("page outbox exceeds byte limit")
	}
	// Read the immutable destination before acquiring the write fence. A later
	// purge/update is rechecked in the authoritative transaction.
	var payload []byte
	if err = p.view(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT payload FROM page_events WHERE sequence=?", sequence).Scan(&payload)
	}); err != nil {
		return err
	}
	var work []Work
	if err = decodeIntoPage(payload, &work); err != nil {
		return err
	}
	if slot >= len(work) || work[slot].URL == "" {
		return protection.ErrBlocked
	}
	refs = append(refs, work[slot].URL, work[slot].Source, work[slot].Scope)
	return p.policy.GuardMany(refs, func() error {
		return p.transact(ctx, func(tx *sql.Tx) error {
			var mask []byte
			if err := tx.QueryRowContext(ctx, "SELECT completed FROM page_events WHERE sequence=?", sequence).Scan(&mask); err != nil {
				return err
			}
			if len(mask) != 16 {
				return errors.New("invalid completion bitmap")
			}
			var bits [16]byte
			copy(bits[:], mask)
			if pageSlotDone(bits, slot) {
				return errors.New("page delivery already completed")
			}
			var stored string
			err := tx.QueryRowContext(ctx, "SELECT message_id FROM page_deliveries WHERE sequence=? AND slot=?", sequence, slot).Scan(&stored)
			if err == nil && stored != messageID {
				return errors.New("page delivery identity conflict")
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			_, err = tx.ExecContext(ctx, "INSERT INTO page_deliveries(sequence,slot,message_id,outputs) VALUES(?,?,?,?) ON CONFLICT(sequence,slot) DO UPDATE SET outputs=excluded.outputs", sequence, slot, messageID, raw)
			return err
		})
	})
}
func (p *PageEvents) LoadDelivery(ctx context.Context, sequence int64, slot int, messageID string) (outputs []types.Message, saved bool, attempts int, err error) {
	err = p.view(ctx, func(tx *sql.Tx) error {
		var raw []byte
		var stored string
		e := tx.QueryRowContext(ctx, "SELECT message_id,outputs,attempts FROM page_deliveries WHERE sequence=? AND slot=?", sequence, slot).Scan(&stored, &raw, &attempts)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		if messageID != stored {
			return errors.New("page outbox identity conflict")
		}
		saved = raw != nil
		if !saved {
			return nil
		}
		if len(raw) > maximumPageEventBytes {
			return errors.New("oversized page outbox")
		}
		return json.Unmarshal(raw, &outputs)
	})
	return
}

func cleanPageOutboxes(ctx context.Context, tx *sql.Tx, event PageEvent, match func(string) bool, remove bool) (int, error) {
	rows, err := tx.QueryContext(ctx, "SELECT slot FROM page_deliveries WHERE sequence=? ORDER BY slot", event.Sequence)
	if err != nil {
		return 0, err
	}
	slots := []int{}
	for rows.Next() {
		var slot int
		if err = rows.Scan(&slot); err != nil {
			break
		}
		slots = append(slots, slot)
		if len(slots) > 128 {
			err = errors.New("too many page outbox slots")
			break
		}
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return 0, err
	}
	changed := 0
	for _, slot := range slots {
		if slot < 0 || slot >= len(event.Work) {
			return changed, errors.New("outbox slot outside page")
		}
		var raw []byte
		if err = tx.QueryRowContext(ctx, "SELECT outputs FROM page_deliveries WHERE sequence=? AND slot=?", event.Sequence, slot).Scan(&raw); err != nil {
			return changed, err
		}
		if len(raw) > maximumPageEventBytes {
			return changed, errors.New("oversized page outbox")
		}
		row := StoredRequest{Work: event.Work[slot], Saved: raw != nil}
		if raw != nil {
			if err = json.Unmarshal(raw, &row.Outputs); err != nil {
				return changed, err
			}
		}
		clean, drop, rewrite, err := cleanStoredRequest(row, match)
		if err != nil {
			return changed, err
		}
		if event.Work[slot].URL == "" && pageSlotDone(event.Completed, slot) {
			drop = true
		}
		if !drop && !rewrite {
			continue
		}
		if !remove {
			return changed, errors.New("matching page outbox remains")
		}
		if drop {
			_, err = tx.ExecContext(ctx, "DELETE FROM page_deliveries WHERE sequence=? AND slot=?", event.Sequence, slot)
		} else {
			raw, err = json.Marshal(clean.Outputs)
			if err == nil {
				_, err = tx.ExecContext(ctx, "UPDATE page_deliveries SET outputs=? WHERE sequence=? AND slot=?", raw, event.Sequence, slot)
			}
		}
		if err != nil {
			return changed, err
		}
		changed++
	}
	return changed, nil
}

type PageDeliveryState struct {
	LastError  string `json:",omitempty"`
	Dispatched bool   `json:",omitempty"`
	MessageID  string
	Outputs    []types.Message
	Saved      bool
	Attempts   int
}

func (p *PageEvents) FrameDeliveries(ctx context.Context, sequence int64) (map[int]PageDeliveryState, error) {
	result := map[int]PageDeliveryState{}
	err := p.view(ctx, func(tx *sql.Tx) error {
		var bytes int64
		if err := tx.QueryRowContext(ctx, "SELECT coalesce(sum(length(outputs)),0) FROM page_deliveries WHERE sequence=?", sequence).Scan(&bytes); err != nil {
			return err
		}
		if bytes > 64<<20 {
			return errors.New("frame outbox exceeds resident byte budget")
		}
		rows, err := tx.QueryContext(ctx, "SELECT slot,message_id,outputs,attempts FROM page_deliveries WHERE sequence=? ORDER BY slot", sequence)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var slot int
			var state PageDeliveryState
			var raw []byte
			if err = rows.Scan(&slot, &state.MessageID, &raw, &state.Attempts); err != nil {
				return err
			}
			if slot < 0 || slot >= 128 || len(raw) > maximumPageEventBytes {
				return errors.New("invalid frame outbox slot")
			}
			state.Saved = raw != nil
			if state.Saved {
				if err = json.Unmarshal(raw, &state.Outputs); err != nil {
					return err
				}
			}
			result[slot] = state
		}
		return rows.Err()
	})
	return result, err
}
func (p *PageEvents) RetryDelivery(ctx context.Context, sequence int64, slot int, messageID string, nextAttempt int) error {
	if sequence < 1 || slot < 0 || slot >= 128 || nextAttempt < 1 || messageID == "" || len(nativeMetadataURLs(messageID)) > 0 {
		return errors.New("invalid durable retry")
	}
	return p.transact(ctx, func(tx *sql.Tx) error {
		var mask []byte
		if err := tx.QueryRowContext(ctx, "SELECT completed FROM page_events WHERE sequence=?", sequence).Scan(&mask); err != nil {
			return err
		}
		if len(mask) != 16 {
			return errors.New("invalid completion bitmap")
		}
		var bits [16]byte
		copy(bits[:], mask)
		if pageSlotDone(bits, slot) {
			return errors.New("retry after completion")
		}
		r, err := tx.ExecContext(ctx, "INSERT INTO page_deliveries(sequence,slot,message_id,attempts) VALUES(?,?,?,?) ON CONFLICT(sequence,slot) DO UPDATE SET attempts=max(attempts,excluded.attempts) WHERE message_id=excluded.message_id", sequence, slot, messageID, nextAttempt)
		if err != nil {
			return err
		}
		n, err := r.RowsAffected()
		if err == nil && n == 0 {
			return errors.New("retry identity conflict")
		}
		return err
	})
}
