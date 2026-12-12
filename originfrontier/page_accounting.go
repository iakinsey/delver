package originfrontier

// URL-accounting cutover binds the native ledger before workers start.
// Workspace owns production migration and its durable operation checkpoints.
import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
)

type urlAccountingCutover struct {
	Digest         [32]byte
	Known, Visited int64
	Policy         string
}

const urlAccountingImportID = "captured-url-accounting-v1"

func (s *SpineStore) accountingCutover() (*urlAccountingCutover, error) {
	v, err := s.acquireView()
	if err != nil {
		return nil, err
	}
	defer v.reader.release()
	raw, closeValue, err := v.reader.Get([]byte("native-url/cutover"))
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer closeValue.Close()
	var state urlAccountingCutover
	if err = json.Unmarshal(raw, &state); err != nil {
		return nil, err
	}
	return &state, nil
}

func (s *SpineStore) setAccountingCutover(ctx context.Context, state urlAccountingCutover, mode byte) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return s.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error {
		prior, err := s.preparedURLValue(v, []byte("native-url/cutover"))
		if err != nil {
			return err
		}
		if len(prior) > 0 && !bytes.Equal(prior, raw) {
			return errors.New("native URL cutover identity changed")
		}
		oldMode, err := s.preparedURLValue(v, []byte("native-url/projected"))
		if err != nil {
			return err
		}
		if bytes.Equal(prior, raw) && bytes.Equal(oldMode, []byte{mode}) {
			return errSpineAlreadyCommitted
		}
		if err = b.Set([]byte("native-url/cutover"), raw, nil); err != nil {
			return err
		}
		if err = b.Set([]byte("native-url/projected"), []byte{mode}, nil); err != nil {
			return err
		}
		return s.requireFormat(b, 9)
	}}).err
}

// Digest the union in exact key order using at most 128 receipts per shard.
// Hashes are exact keys here; duplicates across owners indicate broken routing.
func digestNativeURLReceipts(ctx context.Context, sources []SpineReportSource) (out urlAccountingCutover, err error) {
	type stream struct {
		snapshot *nativeURLReceiptSnapshot
		rows     []report.URLReceipt
		done     bool
	}
	streams := make([]stream, len(sources))
	defer func() {
		for _, stream := range streams {
			if stream.snapshot != nil {
				err = errors.Join(err, stream.snapshot.Close())
			}
		}
	}()
	for i, source := range sources {
		streams[i].snapshot, err = source.Store.openURLReceiptSnapshot(ctx)
		if err != nil {
			return out, err
		}
	}
	h := sha256.New()
	var previous [32]byte
	for {
		selected := -1
		for i := range streams {
			stream := &streams[i]
			if len(stream.rows) == 0 && !stream.done {
				stream.rows, stream.done, err = stream.snapshot.Next(ctx, 128)
				if err != nil {
					return out, err
				}
			}
			if len(stream.rows) > 0 && (selected < 0 || bytes.Compare(stream.rows[0].Key[:], streams[selected].rows[0].Key[:]) < 0) {
				selected = i
			}
		}
		if selected < 0 {
			break
		}
		row := streams[selected].rows[0]
		streams[selected].rows = streams[selected].rows[1:]
		if out.Known > 0 && bytes.Compare(previous[:], row.Key[:]) >= 0 {
			return out, errors.New("duplicate native URL receipt ownership")
		}
		previous = row.Key
		report.HashURLReceipt(h, row)
		out.Known++
		if row.Visited {
			out.Visited++
		}
	}
	copy(out.Digest[:], h.Sum(nil))
	return out, nil
}

func (q *PagedQueue) prepareNativeURLAccounting(ctx context.Context, receiver *report.Store, sources []SpineReportSource) error {
	if q.nativeURLAccounting.Load() {
		return nil
	}
	active, err := receiver.NativeURLAccountingActive(ctx)
	if err != nil {
		return err
	}
	var state *urlAccountingCutover
	if active {
		// A crash after receiver activation resumes only with matching durable
		// preparation on EVERY owner. Never import the stale SQL shadow again.
		for _, source := range sources {
			prior, err := source.Store.accountingCutover()
			if err != nil {
				return err
			}
			if prior == nil || state != nil && *state != *prior {
				return errors.New("native URL activation lacks matching shard preparation")
			}
			state = prior
		}
		if state == nil {
			return errors.New("native URL accounting requires shard owners")
		}
		if err = receiver.ActivateNativeURLAccounting(ctx, state.Digest, state.Known, state.Visited); err != nil {
			return err
		}
	} else {
		// Flush legacy report input while it is still authoritative. There are
		// no worker producers during constructor binding.
		for {
			debt, err := q.ProjectReports(ctx)
			if err != nil {
				return err
			}
			if debt == 0 {
				break
			}
		}
		policy := q.options.Policy.DestinationDigest()
		fence := q.options.Policy.WriteFence()
		snapshot, err := receiver.OpenURLReceiptSnapshot(ctx)
		if err != nil {
			return err
		}
		defer snapshot.Close()
		importers := make([]*nativeURLReceiptImporter, len(sources))
		for i, source := range sources {
			importers[i], err = source.Store.newURLReceiptImporter(urlAccountingImportID, policy)
			if err != nil {
				return err
			}
		}
		h := sha256.New()
		var expected urlAccountingCutover
		for {
			rows, done, err := snapshot.Next(ctx, 128)
			if err != nil {
				return err
			}
			groups := make([][]report.URLReceipt, len(sources))
			for _, row := range rows {
				owner := q.ownerIndex(site.Key(site.HTTPURL(row.Host)))
				groups[owner] = append(groups[owner], row)
				report.HashURLReceipt(h, row)
				expected.Known++
				if row.Visited {
					expected.Visited++
				}
			}
			// Distinct owners have independent transactions. Keep the source
			// window at128 total receipts, but overlap their durable commits.
			// Join every result before advancing the source cursor or returning.
			finished := make(chan error, len(groups))
			started := 0
			for i, group := range groups {
				if len(group) == 0 {
					continue
				}
				started++
				go func(i int, rows []report.URLReceipt) { finished <- importers[i].Import(ctx, rows) }(i, group)
			}
			var importErr error
			for i := 0; i < started; i++ {
				importErr = errors.Join(importErr, <-finished)
			}
			if importErr != nil {
				return importErr
			}
			if done {
				break
			}
		}
		copy(expected.Digest[:], h.Sum(nil))
		if expected.Known != snapshot.Counts.Known || expected.Visited != snapshot.Counts.Visited {
			return errors.New("legacy URL receipt counters disagree")
		}
		if err = snapshot.Close(); err != nil {
			return err
		}
		actual, err := digestNativeURLReceipts(ctx, sources)
		if err != nil {
			return err
		}
		if actual != expected {
			return errors.New("imported native URL receipts differ from source")
		}
		expected.Policy = policy
		if err = fence(); err != nil {
			return err
		}
		for _, source := range sources {
			if err = source.Store.setAccountingCutover(ctx, expected, 2); err != nil {
				return err
			}
		}
		if err = fence(); err != nil {
			return err
		}
		if err = receiver.ActivateNativeURLAccounting(ctx, expected.Digest, expected.Known, expected.Visited); err != nil {
			return err
		}
		state = &expected
	}
	if state == nil {
		return errors.New("native URL accounting requires shard owners")
	}
	for _, source := range sources {
		if err = source.Store.setAccountingCutover(ctx, *state, 1); err != nil {
			return err
		}
	}
	writer := &nativeHTTPReporter{queue: q}
	writer.unbind, err = receiver.BindNativeURLWriter(ctx, writer)
	if err != nil {
		return err
	}
	q.nativeHTTPWriter.Store(writer)
	q.nativeURLAccounting.Store(true)
	return nil
}
