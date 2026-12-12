package originfrontier

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

// Only unfinished work is indexed here. Queue completion removes the pending
// reference; analysis completion removes its separately owned delivery token.
// This prevents the fetch-to-analysis handoff from looking like an idle URL.
func lifecycleActivePrefix(uri string) []byte {
	if canonical, _, err := report.Normalize(uri); err == nil {
		uri = canonical
	}
	h := sha256.Sum256([]byte(uri))
	return append([]byte("lifecycle/active/"), h[:]...)
}
func lifecyclePendingKey(uri string, sequence uint64, slot int) []byte {
	key := append(lifecycleActivePrefix(uri), 'p')
	var ref [9]byte
	binary.BigEndian.PutUint64(ref[:8], sequence)
	ref[8] = byte(slot)
	return append(key, ref[:]...)
}
func lifecycleAnalysisKey(uri, id string) []byte {
	h := sha256.Sum256([]byte(id))
	return append(append(lifecycleActivePrefix(uri), 'a'), h[:]...)
}
func lifecycleFinishedKey(uri, id string) []byte {
	if canonical, _, err := report.Normalize(uri); err == nil {
		uri = canonical
	}
	h := sha256.Sum256([]byte(uri))
	key := append([]byte("lifecycle/finished/"), h[:]...)
	request := sha256.Sum256([]byte(id))
	return append(key, request[:]...)
}
func (s *SpineStore) preparePendingActivity(v *spineView, batch *pebble.Batch, page SpinePage, work []Work) error {
	if !v.Lifecycle || s.lifecyclePolicy.Load() == nil {
		return nil
	}
	for slot, w := range work {
		canonical, _, e := report.Normalize(w.URL)
		if e != nil {
			return e
		}
		if e := preparedURLSet(v, batch, lifecyclePendingKey(canonical, page.Sequence, slot), []byte(canonical)); e != nil {
			return e
		}
	}
	return nil
}
func (s *SpineStore) prepareAnalysisActivity(v *spineView, batch *pebble.Batch, work Work, outputs []types.Message) error {
	uri := work.URL
	if !v.Lifecycle || s.lifecyclePolicy.Load() == nil {
		return nil
	}
	canonicalURI, _, err := report.Normalize(uri)
	if err != nil {
		return err
	}
	uri = canonicalURI
	for _, output := range outputs {
		var response message.FetcherResponse
		if e := json.Unmarshal(output.Message, &response); e != nil {
			return e
		}
		canonical, _, e := report.Normalize(response.URI)
		if e != nil {
			return e
		}
		if canonical != uri || response.RequestID == "" {
			return errors.New("analysis activity requires matching request identity")
		}
		finished, e := s.preparedURLValue(v, lifecycleFinishedKey(uri, string(response.RequestID)))
		if e != nil {
			return e
		}
		if len(finished) > 0 {
			if string(finished) != uri {
				return errors.New("finished analysis identity mismatch")
			}
			continue
		}
		terminal, e := s.preparedURLValue(v, lifecycleRecordKey(uri))
		if e != nil {
			return e
		}
		if len(terminal) > 0 {
			var row terminalWorkState
			if e = json.Unmarshal(terminal, &row); e != nil {
				return e
			}
			if row.Work.URL != uri {
				return errors.New("terminal activity identity mismatch")
			}
			if row.Work.RequestID == string(response.RequestID) {
				continue
			}
		}
		value := []byte(uri)
		var metadata readyRequestMetadata
		if work.Extra != "" {
			_ = json.Unmarshal([]byte(work.Extra), &metadata)
		}
		if work.Repeated || work.RepeatedExempt || len(metadata.SourceOrigins) > 0 {
			value, e = json.Marshal(lifecycleAnalysisReference{Version: 1, URI: uri, Repeated: work.Repeated, Exempt: work.RepeatedExempt, Origins: metadata.SourceOrigins})
			if e != nil {
				return e
			}
			if e = s.requirePreparedFormat(v, batch, 27); e != nil {
				return e
			}
		}
		if e = preparedURLSet(v, batch, lifecycleAnalysisKey(uri, string(response.RequestID)), value); e != nil {
			return e
		}
	}
	return nil
}
func (s *SpineStore) prepareFinishAnalysis(v *spineView, batch *pebble.Batch, work Work) error {
	if work.RequestID == "" {
		return nil
	}
	canonical, _, err := report.Normalize(work.URL)
	if err != nil {
		return err
	}
	work.URL = canonical
	pending, e := s.preparedURLValue(v, lifecycleActivityCursorKey)
	if e != nil {
		return e
	}
	if len(pending) > 0 {
		if e = preparedURLSet(v, batch, lifecycleFinishedKey(work.URL, work.RequestID), []byte(work.URL)); e != nil {
			return e
		}
	}
	return preparedURLSet(v, batch, lifecycleAnalysisKey(work.URL, work.RequestID), nil)
}
func (s *SpineStore) HasLifecycleActivity(ctx context.Context, uri string) (bool, error) {
	if e := ctx.Err(); e != nil {
		return false, e
	}
	v, e := s.acquireView()
	if e != nil {
		return false, e
	}
	defer v.reader.release()
	canonical, _, e := report.Normalize(uri)
	if e != nil {
		return false, e
	}
	uri = canonical
	prefix := lifecycleActivePrefix(uri)
	iter, e := v.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: prefix})
	if e != nil {
		return false, e
	}
	defer iter.Close()
	found := iter.SeekGE(prefix)
	if found && !bytes.HasPrefix(iter.Key(), prefix) {
		found = false
	}
	if !found {
		return false, iter.Error()
	}
	if actual, _, e := readLifecycleAnalysisReference(iter.Value()); e != nil || actual != uri {
		return false, errors.New("lifecycle activity identity mismatch")
	}
	return true, ctx.Err()
}

// The unfinished analysis token carries only scheduling facts that are absent
// from the unchanged worker message. Ordinary tokens retain their compact URI.
type lifecycleAnalysisReference struct {
	Version  int     `json:"version"`
	URI      string  `json:"uri"`
	Repeated bool    `json:"repeated,omitempty"`
	Exempt   bool    `json:"exempt,omitempty"`
	Origins  []int64 `json:"origins,omitempty"`
}

func readLifecycleAnalysisReference(raw []byte) (string, *lifecycleAnalysisReference, error) {
	if len(raw) > 0 && raw[0] == '{' {
		var row lifecycleAnalysisReference
		if e := json.Unmarshal(raw, &row); e != nil {
			return "", nil, e
		}
		canonical, _, e := report.Normalize(row.URI)
		if e != nil || canonical != row.URI || row.Version != 1 || len(row.Origins) > 128 {
			return "", nil, errors.New("invalid analysis scheduling reference")
		}
		return row.URI, &row, nil
	}
	return string(raw), nil, nil
}
func (s *SpineStore) prepareTerminalScheduling(v *spineView, work Work) (Work, error) {
	if work.RequestID == "" {
		return work, nil
	}
	raw, e := s.preparedURLValue(v, lifecycleAnalysisKey(work.URL, work.RequestID))
	if e != nil || len(raw) == 0 {
		return work, e
	}
	uri, row, e := readLifecycleAnalysisReference(raw)
	if e != nil {
		return work, e
	}
	if uri != work.URL {
		return work, errors.New("analysis scheduling identity mismatch")
	}
	if row == nil {
		return work, nil
	}
	work.Repeated, work.RepeatedExempt = row.Repeated, row.Exempt
	if len(row.Origins) > 0 {
		var metadata readyRequestMetadata
		if work.Extra != "" {
			if e = json.Unmarshal([]byte(work.Extra), &metadata); e != nil {
				return work, e
			}
		}
		metadata.SourceOrigins = append([]int64(nil), row.Origins...)
		encoded, e := json.Marshal(metadata)
		if e != nil {
			return work, e
		}
		work.Extra = string(encoded)
	}
	return work, nil
}
