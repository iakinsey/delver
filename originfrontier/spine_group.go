package originfrontier

import (
	"errors"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

type spineCompletionReply struct {
	request spineRequest
	result  spineResult
}

const nativeCommitWorkBudget = 128

// Completion records share the same bounded waiting-input pass as native graph
// facts. Both use the candidate view; arbitrary callbacks and immutable appends
// retain their own turns.
func (s *SpineStore) prepareWaitingCompletions(view *spineView, batch *pebble.Batch, slots int) ([]spineCompletionReply, *spineRequest, error) {
	return s.prepareWaitingInputs(view, batch, spineRequest{nativeWork: max(1, slots)})
}

// Preparation is shared by ordinary owner turns and eligible retirement pairs.
// It stages data without committing or publishing the candidate view.
func (s *SpineStore) prepareMutation(request spineRequest, view *spineView, batch *pebble.Batch) (result spineResult) {
	if err := request.ctx.Err(); err != nil {
		return spineResult{err: err}
	}
	s.waitNS.Add(time.Since(request.queued).Nanoseconds())
	if request.apply != nil {
		result.err = request.apply(view, batch)
	} else if request.work != nil {
		result.pages, result.err = s.prepareAppend(view, batch, request.identity, request.work)
		if len(result.pages) > 0 {
			result.page = result.pages[0]
		}
	} else {
		result.err = s.prepareComplete(view, batch, request.sequence, request.slots)
	}
	if result.err == nil && request.apply == nil && batch.Count() == 0 {
		result.err = errSpineAlreadyCommitted
	}
	return result
}

// Native input and completion bitmaps use the same candidate view. Native
// callbacks have independent immutable receipt keys: duplicate keys wait for
// the next turn because their receipt reads use committed storage. No wait for
// arrivals is introduced, and arbitrary callbacks remain separate.
func (s *SpineStore) prepareWaitingInputs(view *spineView, batch *pebble.Batch, first spineRequest) ([]spineCompletionReply, *spineRequest, error) {
	var replies []spineCompletionReply
	workUsed, rowsUsed := first.nativeWork, first.nativeRows
	guarded := first.commitGuard != nil
	keys := map[string]bool{}
	if first.nativeKey != "" {
		keys[first.nativeKey] = true
	}
	for members := 1; members < 128; members++ {
		var next spineRequest
		select {
		case next = <-s.writes:
		default:
			return replies, nil, nil
		}
		work, rows := next.nativeWork, next.nativeRows
		completion := next.apply == nil && next.work == nil && !next.retire
		if completion {
			work, rows = max(1, len(next.slots)), 0
		}
		if next.close || !completion && (next.nativeKey == "" || keys[next.nativeKey]) || work+rows < 1 || workUsed+work > nativeCommitWorkBudget || rowsUsed+rows > 512 {
			if workUsed+work > nativeCommitWorkBudget {
				s.nativeGroupWorkBound.Add(1)
			}
			if rowsUsed+rows > 512 {
				s.nativeGroupRowsBound.Add(1)
			}
			return replies, &next, nil
		}
		candidate := *view
		staged := s.db.NewBatch()
		result := s.prepareMutation(next, &candidate, staged)
		workUsed += work
		rowsUsed += rows
		if next.nativeKey != "" {
			keys[next.nativeKey] = true
		}
		if errors.Is(result.err, errSpineAlreadyCommitted) {
			result.err = nil
			next.committed = nil // Replay has no newly prepared derived state.
			next.commitGuard = nil
			staged.Close()
			replies = append(replies, spineCompletionReply{next, result})
			continue
		}
		if result.err != nil {
			staged.Close()
			next.reply(result)
			continue
		}
		bytesFull := len(batch.Repr())+len(staged.Repr()) > maximumPageEventBytes-(32<<10)
		recordsFull := (guarded || next.commitGuard != nil) && uint64(batch.Count())+uint64(staged.Count()) > 128
		if bytesFull || recordsFull {
			if bytesFull {
				s.nativeGroupByteBound.Add(1)
			}
			if recordsFull {
				s.nativeGroupWorkBound.Add(1)
			}
			staged.Close()
			next.queued = time.Now()
			return replies, &next, nil
		}
		err := applySpineBatch(batch, staged)
		staged.Close()
		replies = append(replies, spineCompletionReply{next, result})
		if err != nil {
			return replies, nil, err
		}
		*view = candidate
		guarded = guarded || next.commitGuard != nil
	}
	return replies, nil, nil
}
