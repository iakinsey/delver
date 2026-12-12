package originfrontier

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
)

type spineFailed struct {
	Dispatched bool `json:",omitempty"`
	MessageID  string
	Work       Work
	Outputs    []types.Message
	Saved      bool
	Attempts   int
}
type spineRecovered struct {
	Recrawl  bool
	Sequence uint64
}

func spineSlotKey(prefix byte, sequence int64, slot int) []byte {
	return append(spineKey(prefix, uint64(sequence)), byte(slot))
}

// Terminal delivery state shares the existing owner's synchronous completion
// transaction. It is authoritative queue state, never disposable retirement.
func (b *SpinePageBackend) FailDelivery(ctx context.Context, sequence int64, slot int, id string, work Work, attempts int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if sequence < 1 || slot < 0 || slot >= 128 || id == "" || len(id) > 256 || len(nativeMetadataURLs(id)) != 0 || attempts < 1 {
		return errors.New("invalid terminal spine delivery")
	}
	frame, err := b.Frame(ctx, sequence)
	if errors.Is(err, sql.ErrNoRows) {
		view, e := b.Store.acquireView()
		if e != nil {
			return e
		}
		defer view.reader.release()
		raw, c, e := view.reader.Get(spineSlotKey('f', sequence, slot))
		if e != nil {
			if errors.Is(e, pebble.ErrNotFound) {
				return sql.ErrNoRows
			}
			return e
		}
		defer c.Close()
		var previous spineFailed
		if e = json.Unmarshal(raw, &previous); e != nil {
			return e
		}
		if previous.MessageID != id {
			return errors.New("terminal spine identity conflict")
		}
		return nil
	}
	if err != nil {
		return err
	}
	if slot >= len(frame.Work) {
		return errors.New("terminal spine slot outside page")
	}
	states, err := b.FrameDeliveries(ctx, sequence)
	if err != nil {
		return err
	}
	state := states[slot]
	if state.MessageID != "" && state.MessageID != id {
		return errors.New("terminal spine identity conflict")
	}
	clean, drop, _, err := cleanStoredRequest(StoredRequest{Work: frame.Work[slot], Outputs: state.Outputs, Saved: state.Saved}, func(uri string) bool { return pageBlockedURL(b.Store.policy, uri) })
	if err != nil {
		return err
	}
	if drop {
		return protection.ErrBlocked
	}
	row := spineFailed{Dispatched: true, MessageID: id, Work: clean.Work, Attempts: attempts, Saved: clean.Saved}
	row.Work.MessageID = id
	row.Work.QueueAttempts = attempts
	row.Work.LastError = b.Store.policy.FailureCause(work.LastError)
	refs := append([]string{row.Work.URL, row.Work.Source, row.Work.Scope}, nativeMetadataURLs(row.Work.Extra, row.Work.LastError)...)
	for _, out := range clean.Outputs {
		if out.MessageType != types.FetcherResponseType {
			return errors.New("unsupported failed spine output")
		}
		raw, e := b.Store.policy.SanitizePayload(out.Message)
		if e != nil {
			return e
		}
		if raw == nil && len(out.Message) > 0 {
			continue
		}
		out.Message = raw
		row.Outputs = append(row.Outputs, out)
		refs = append(refs, protection.PayloadURLs(raw)...)
	}
	encoded, err := json.Marshal(row)
	if err != nil {
		return err
	}
	if len(encoded) > maximumPageEventBytes {
		return errors.New("failed spine metadata exceeds byte bound")
	}
	expected, _ := json.Marshal(state)
	return b.Store.policy.GuardMany(refs, func() error {
		return b.Store.submit(ctx, spineRequest{apply: func(v *spineView, batch *pebble.Batch) error {
			key := spineSlotKey('f', sequence, slot)
			previous, c, e := b.Store.readGet(key)
			if e == nil {
				var old spineFailed
				e = json.Unmarshal(previous, &old)
				c.Close()
				if e != nil {
					return e
				}
				if old.MessageID != id {
					return errors.New("terminal spine identity conflict")
				}
				return errSpineAlreadyCommitted
			}
			if !errors.Is(e, pebble.ErrNotFound) {
				return e
			}
			value, found := v.Pages.Get(spineKey('h', uint64(sequence)))
			if !found {
				return sql.ErrNoRows
			}
			page := value.(SpinePage)
			if pageSlotDone(page.Completed, slot) {
				return errors.New("terminal spine slot already completed")
			}
			current := PageDeliveryState{}
			raw, c, e := b.Store.readGet(spineDeliveryKey(uint64(sequence), slot))
			if e == nil {
				e = json.Unmarshal(raw, &current)
				c.Close()
				if e != nil {
					return e
				}
			} else if !errors.Is(e, pebble.ErrNotFound) {
				return e
			}
			actual, _ := json.Marshal(current)
			if !bytes.Equal(actual, expected) {
				return protection.ErrChanged
			}
			if e = batch.Set(key, encoded, nil); e != nil {
				return e
			}
			if settings := b.Store.lifecyclePolicy.Load(); settings != nil {
				if e = b.Store.prepareTerminalState(v, batch, "failed-"+id, row.Work, time.Now().UnixNano(), true, false, *settings, 0); e != nil && !errors.Is(e, errSpineAlreadyCommitted) {
					return e
				}
			}
			if e = b.Store.prepareDispatchAccounting(v, batch, row.Work, &current); e != nil {
				return e
			}
			if e = b.Store.prepareComplete(v, batch, uint64(sequence), []int{slot}); e != nil {
				return e
			}
			v.Completed--
			v.Failed++
			return b.Store.requireFormat(batch, 5)
		}}).err
	})
}

func (b *SpinePageBackend) Failed(ctx context.Context, offset, limit int) ([]queue.FailedRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if offset < 0 || limit < 1 || limit > 200 {
		return nil, errors.New("invalid failed spine bounds")
	}
	view, err := b.Store.acquireView()
	if err != nil {
		return nil, err
	}
	defer view.reader.release()
	iter, err := view.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: spineKey('f', 0), UpperBound: spineKey('f', 1<<56)})
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	out := []queue.FailedRecord{}
	at := 0
	for iter.First(); iter.Valid() && len(out) < limit; iter.Next() {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		if at < offset {
			at++
			continue
		}
		key := iter.Key()
		if len(key) != 10 {
			return nil, errors.New("invalid failed spine key")
		}
		var row struct {
			MessageID string
			Attempts  int
			Work      struct{ LastError string }
		}
		if len(iter.Value()) > maximumPageEventBytes {
			return nil, errors.New("failed spine metadata exceeds byte bound")
		}
		if err = json.Unmarshal(iter.Value(), &row); err != nil {
			return nil, err
		}
		seq := binary.BigEndian.Uint64(key[1:9])
		out = append(out, queue.FailedRecord{ID: fmt.Sprintf("%d:%d", seq, key[9]), MessageID: row.MessageID, Attempts: row.Attempts, State: "failed", Error: b.Store.policy.FailureCause(row.Work.LastError)})
	}
	return out, iter.Error()
}

func (b *SpinePageBackend) RecoverFailed(ctx context.Context, sequence int64, slot int, recrawl bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if sequence < 1 || slot < 0 || slot >= 128 {
		return errors.New("invalid failed spine identity")
	}
	failedKey := spineSlotKey('f', sequence, slot)
	recoveredKey := spineSlotKey('z', sequence, slot)
	view, err := b.Store.acquireView()
	if err != nil {
		return err
	}
	raw, c, err := view.reader.Get(failedKey)
	if err != nil {
		if !errors.Is(err, pebble.ErrNotFound) {
			view.reader.release()
			return err
		}
		prior, closer, e := view.reader.Get(recoveredKey)
		if e != nil {
			view.reader.release()
			return sql.ErrNoRows
		}
		var recovered spineRecovered
		e = json.Unmarshal(prior, &recovered)
		closer.Close()
		view.reader.release()
		if e != nil {
			return e
		}
		if recovered.Recrawl != recrawl {
			return errors.New("failed delivery recovered with different mode")
		}
		return nil
	}
	previous := append([]byte(nil), raw...)
	var row spineFailed
	err = json.Unmarshal(raw, &row)
	c.Close()
	view.reader.release()
	if err != nil {
		return err
	}
	clean, drop, _, err := cleanStoredRequest(StoredRequest{Work: row.Work, Outputs: row.Outputs, Saved: row.Saved}, func(uri string) bool { return pageBlockedURL(b.Store.policy, uri) })
	if err != nil {
		return err
	}
	if drop {
		return protection.ErrBlocked
	}
	work := clean.Work
	work.ID = 0
	work.QueueAttempts = 0
	work.LastError = ""
	work.MessageID = row.MessageID
	if recrawl {
		work.MessageID = string(types.NewV4())
		work.RequestID = string(types.NewV4())
		clean.Outputs = nil
		clean.Saved = false
	}
	refs := append([]string{work.URL, work.Source, work.Scope}, nativeMetadataURLs(work.Extra)...)
	for i, out := range clean.Outputs {
		if out.MessageType != types.FetcherResponseType {
			return errors.New("unsupported failed spine output")
		}
		data, e := b.Store.policy.SanitizePayload(out.Message)
		if e != nil {
			return e
		}
		if data == nil && len(out.Message) > 0 {
			return protection.ErrBlocked
		}
		clean.Outputs[i].Message = data
		refs = append(refs, protection.PayloadURLs(data)...)
	}
	return b.Store.policy.GuardMany(refs, func() error {
		return b.Store.submit(ctx, spineRequest{apply: func(v *spineView, batch *pebble.Batch) error {
			current, c, e := b.Store.readGet(failedKey)
			if errors.Is(e, pebble.ErrNotFound) {
				prior, closer, e := b.Store.readGet(recoveredKey)
				if e != nil {
					return sql.ErrNoRows
				}
				defer closer.Close()
				var old spineRecovered
				if e = json.Unmarshal(prior, &old); e != nil {
					return e
				}
				if old.Recrawl != recrawl {
					return errors.New("failed delivery recovered with different mode")
				}
				return errSpineAlreadyCommitted
			}
			if e != nil {
				return e
			}
			same := bytes.Equal(current, previous)
			c.Close()
			if !same {
				return protection.ErrChanged
			}
			pages, e := b.Store.prepareAppend(v, batch, fmt.Sprintf("recover-%d-%d", sequence, slot), []Work{work})
			if e != nil {
				return e
			}
			if len(pages) != 1 {
				return errors.New("invalid recovered spine frame")
			}
			delivery, e := json.Marshal(PageDeliveryState{Dispatched: row.Dispatched && !recrawl, MessageID: work.MessageID, Outputs: clean.Outputs, Saved: clean.Saved})
			if e != nil {
				return e
			}
			if e = batch.Set(spineDeliveryKey(pages[0].Sequence, 0), delivery, nil); e != nil {
				return e
			}
			receipt, _ := json.Marshal(spineRecovered{recrawl, pages[0].Sequence})
			if e = batch.Set(recoveredKey, receipt, nil); e != nil {
				return e
			}
			if e = batch.Delete(failedKey, nil); e != nil {
				return e
			}
			if v.Failed == 0 {
				return errors.New("failed spine counter underflow")
			}
			v.Failed--
			return b.Store.requireFormat(batch, 5)
		}}).err
	})
}
