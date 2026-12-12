package originfrontier

// Slot acknowledgments update a 16-byte page bitmap. They do not create,
// query or rewrite per-URL scheduling rows. Scheduling state belongs to the
// resident owner; this ledger is its restart/replay boundary.
import (
	"context"
	"database/sql"
	"errors"
)

func pageSlotDone(mask [16]byte, slot int) bool { return mask[slot/8]&(1<<uint(slot%8)) != 0 }
func pageSetDone(mask *[16]byte, slot int)      { mask[slot/8] |= 1 << uint(slot%8) }
func pageAllDone(mask [16]byte, count int) bool {
	for i := 0; i < count; i++ {
		if !pageSlotDone(mask, i) {
			return false
		}
	}
	return true
}

func (p *PageEvents) Complete(ctx context.Context, sequence int64, slots []int) (allDone bool, err error) {
	if sequence < 1 || len(slots) == 0 || len(slots) > 128 {
		return false, errors.New("bounded page completion required")
	}
	// The owner validates the delivery generation. A completed slot can be
	// acknowledged again after restart, but can never become pending again.
	err = p.transact(ctx, func(tx *sql.Tx) error { return finishPageSlots(ctx, tx, sequence, slots, false, &allDone) })
	if err != nil {
		allDone = false
	}
	return
}

// finishPageSlots shares the completion transaction with failed-record
// preservation. A terminal worker failure must not silently discard its input.
func finishPageSlots(ctx context.Context, tx *sql.Tx, sequence int64, slots []int, failed bool, allDone *bool) error {

	var raw, maskBytes []byte
	if e := tx.QueryRowContext(ctx, "SELECT payload,completed FROM page_events WHERE sequence=?", sequence).Scan(&raw, &maskBytes); e != nil {
		if errors.Is(e, sql.ErrNoRows) {
			*allDone = true
			return nil
		}
		return e
	}
	if len(raw) > maximumPageEventBytes || len(maskBytes) != 16 {
		return errors.New("invalid durable page completion")
	}
	var work []Work
	if e := decodeIntoPage(raw, &work); e != nil {
		return e
	}
	if len(work) == 0 || len(work) > 128 {
		return errors.New("invalid page slot count")
	}
	var mask [16]byte
	copy(mask[:], maskBytes)
	newlyDone := 0
	for _, slot := range slots {
		if slot < 0 || slot >= len(work) {
			return errors.New("completion outside page")
		}
		if !pageSlotDone(mask, slot) {
			newlyDone++
		}
		pageSetDone(&mask, slot)
	}
	for _, slot := range slots {
		if _, e := tx.ExecContext(ctx, "DELETE FROM page_deliveries WHERE sequence=? AND slot=?", sequence, slot); e != nil {
			return e
		}
	}
	counter := "completed"
	if failed {
		counter = "failed"
	}
	if _, e := tx.ExecContext(ctx, "UPDATE page_totals SET pending=pending-?,"+counter+"="+counter+"+? WHERE id=1", newlyDone, newlyDone); e != nil {
		return e
	}
	if e := updatePageOrigins(ctx, tx, sequence, work, mask); e != nil {
		return e
	}
	*allDone = pageAllDone(mask, len(work))
	if *allDone {
		_, e := tx.ExecContext(ctx, "DELETE FROM page_events WHERE sequence=?", sequence)
		return e
	}
	_, e := tx.ExecContext(ctx, "UPDATE page_events SET completed=? WHERE sequence=?", mask[:], sequence)
	return e
}
