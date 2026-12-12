package originfrontier

// NativeEffects commits analysis discoveries and report projection input in
// their authoritative shard. SQL remains the derived report read model.
import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
)

var errNativeEffectsReplay = errors.New("native effects replay changed input")

type TerminalObservation struct {
	OwnerClock  bool `json:",omitempty"`
	Unavailable bool `json:",omitempty"`
	Work        Work
	At          int64
	Excluded    bool `json:",omitempty"`
}

type NativeEffects struct {
	Terminal    *TerminalObservation `json:",omitempty"`
	AccountURLs bool                 `json:",omitempty"`
	ReceiptOnly bool                 `json:",omitempty"`
	Identity    string
	Work        []Work
	Edges       []report.URL
	Record      *report.SavedRecord
	Visited     []string
	Repeated    []repetition.Update `json:",omitempty"`
	Routing     *NativeRouting      `json:",omitempty"`
}

// ReportEffect keeps only report metadata. Discovery payloads stay in their
// existing immutable pages, never copied into a second event body.
type ReportEffect struct {
	Traps       []report.TrapUpdate    `json:",omitempty"`
	URLRemovals []report.URLRemoval    `json:",omitempty"`
	AccountURLs bool                   `json:",omitempty"`
	URLChanges  []report.URLTransition `json:",omitempty"`
	Sequence    uint64
	Identity    string
	Pages       []uint64
	Edges       []report.URL
	Record      *report.SavedRecord
	Visited     []string
	Repeated    []repetition.Update `json:",omitempty"`
}
type nativeEffectIdentity struct {
	Digest   [32]byte
	Sequence uint64
	Pages    []uint64
}

func (s *SpineStore) CommitEffects(ctx context.Context, e NativeEffects) (ReportEffect, error) {
	request, refs, out, err := s.prepareNativeEffects(e)
	if err != nil {
		return ReportEffect{}, err
	}
	err = s.guardNativePolicy(refs, func() error {
		s.countNativeInput(request)
		return s.submit(ctx, request).err
	})
	return *out, err
}

// Attribute admission waiting separately from the authoritative shard's
// preparation, queue and synchronous commit. Enforcement remains unchanged.
func (s *SpineStore) guardNativePolicy(refs []string, apply func() error) error {
	started := time.Now()
	entered := false
	var finished time.Time
	err := s.policy.GuardMany(refs, func() error {
		entered = true
		s.nativePolicyGate.observe(time.Since(started), nil)
		defer func() { finished = time.Now() }()
		return apply()
	})
	if !entered {
		s.nativePolicyGate.observe(time.Since(started), err)
	} else {
		s.nativePolicyRelease.observe(time.Since(finished), nil)
	}
	return err
}
func (s *SpineStore) countNativeInput(r spineRequest) {
	s.nativeInputAttempts.Add(1)
	s.nativeInputRows.Add(int64(r.nativeRows))
	s.nativeInputWork.Add(int64(r.nativeWork))
}
func (s *SpineStore) prepareNativeEffects(e NativeEffects) (spineRequest, []string, *ReportEffect, error) {
	if err := validateNativeRepeatedLocations(e.Repeated); err != nil {
		return spineRequest{}, nil, nil, err
	}
	reportRows := report.SourceReportRows(report.SourceReport{Edges: e.Edges, Visited: e.Visited, Record: e.Record, Repeated: e.Repeated})
	if e.ReceiptOnly {
		if len(e.Work)+len(e.Edges)+len(e.Visited)+len(e.Repeated) > 0 || e.Record != nil || e.Routing != nil || e.Terminal != nil {
			return spineRequest{}, nil, nil, errors.New("receipt-only effects contain data")
		}
		reportRows = 1
	}
	routingRefs, routingWork, routingRows, err := s.validateRouting(e.Routing)
	if err != nil {
		return spineRequest{}, nil, nil, err
	}
	if len(e.Work)+routingWork > nativeCommitWorkBudget || reportRows+routingRows > 512 {
		return spineRequest{}, nil, nil, errors.New("native routing exceeds input bounds")
	}
	if e.Identity == "" || len(e.Identity) > 256 || len(nativeMetadataURLs(e.Identity)) != 0 || len(e.Work) > 128 || len(e.Edges) > 128 || len(e.Visited) > 128 || len(e.Repeated) > 128 || reportRows > 512 {
		return spineRequest{}, nil, nil, errors.New("bounded native effects required")
	}
	if len(e.Work)+len(e.Edges)+len(e.Visited)+len(e.Repeated) == 0 && e.Record == nil && e.Routing == nil && !e.ReceiptOnly {
		return spineRequest{}, nil, nil, errors.New("empty native effects")
	}
	// Each destination belongs to this physical shard. An edge's source may be
	// elsewhere: incoming edges belong to their destination, not a global writer.
	owned := func(raw string) bool {
		u, err := url.Parse(raw)
		return err == nil && u.User == nil && u.Hostname() != "" && (u.Scheme == "http" || u.Scheme == "https") && s.buckets[readyBucket(site.Key(raw), 4096)]
	}
	refs := routingRefs
	for _, w := range e.Work {
		u, err := url.Parse(w.URL)
		if len(nativeMetadataURLs(w.MessageID, w.RequestID)) != 0 {
			return spineRequest{}, nil, nil, errors.New("native identity contains destination")
		}
		if err != nil || !owned(w.URL) || w.Origin != u.Scheme+"://"+u.Host || w.Site != site.Key(w.URL) || w.Depth < 0 || w.Hops < 0 {
			return spineRequest{}, nil, nil, errors.New("invalid native destination")
		}
		refs = append(refs, w.URL, w.Source, w.Scope)
		refs = append(refs, nativeMetadataURLs(w.Extra, w.LastError)...)
	}
	for _, edge := range e.Edges {
		if !owned(edge.URI) {
			return spineRequest{}, nil, nil, errors.New("foreign native edge destination")
		}
		refs = append(refs, edge.URI, edge.Origin)
	}
	for _, uri := range e.Visited {
		if !owned(uri) {
			return spineRequest{}, nil, nil, errors.New("foreign native response")
		}
		refs = append(refs, uri)
	}
	if e.Record != nil {
		record := *e.Record
		canonical, host, err := report.Normalize(record.URI)
		if err != nil || record.Key == "" || len(record.Key) > 256 || len(nativeMetadataURLs(record.Key)) != 0 || record.Host != "" && record.Host != host {
			return spineRequest{}, nil, nil, errors.New("invalid native saved record identity")
		}
		record.URI, record.Host = canonical, host
		e.Record = &record
		if !owned(e.Record.URI) {
			return spineRequest{}, nil, nil, errors.New("foreign native saved record")
		}
		refs = append(refs, e.Record.URI, e.Record.Redirect)
		refs = append(refs, nativeMetadataURLs(e.Record.Title, e.Record.Error)...)
	}

	if e.Terminal != nil {
		w := e.Terminal.Work
		u, err := url.Parse(w.URL)
		if s.lifecyclePolicy.Load() == nil || e.Record == nil || w.URL != e.Record.URI || (e.Terminal.At < 1 && !e.Terminal.Unavailable || e.Terminal.Unavailable && e.Terminal.At != 0) || err != nil || !owned(w.URL) || w.Origin != u.Scheme+"://"+u.Host || w.Site != site.Key(w.URL) || w.Depth < 0 || w.Hops < 0 || len(nativeMetadataURLs(w.MessageID, w.RequestID)) > 0 {
			return spineRequest{}, nil, nil, errors.New("configured lifecycle and matching terminal observation required")
		}
		refs = append(refs, w.URL, w.Source, w.Scope)
		refs = append(refs, nativeMetadataURLs(w.Extra, w.LastError)...)
	}

	for _, change := range e.Repeated {
		if change.Host != nil {
			refs = append(refs, change.Host.URI)
			refs = append(refs, nativeMetadataURLs(change.Host.Reason)...)
		}
		for _, host := range change.Hosts {
			refs = append(refs, host.URI)
			refs = append(refs, nativeMetadataURLs(host.Reason)...)
		}
		for _, family := range change.Families {
			refs = append(refs, family.Representative)
		}
	}

	raw, err := json.Marshal(e)
	if err != nil {
		return spineRequest{}, nil, nil, err
	}
	if len(raw) > maximumPageEventBytes {
		return spineRequest{}, nil, nil, errors.New("native effects exceed byte bound")
	}
	// Clone caller-owned maps/slices before entering the owner mailbox.
	// Reset slice headers first: unmarshaling into the shallow argument copy
	// would reuse the caller's backing arrays, including during concurrent replay.
	e = NativeEffects{}
	if err = json.Unmarshal(raw, &e); err != nil {
		return spineRequest{}, nil, nil, err
	}
	digest := sha256.Sum256(raw)
	identity := sha256.Sum256([]byte(e.Identity))
	key := append([]byte{'j'}, identity[:]...)
	var out ReportEffect
	request := spineRequest{groupable: true, nativeKey: string(key), nativeWork: len(e.Work) + routingWork, nativeRows: reportRows + routingRows, apply: func(view *spineView, batch *pebble.Batch) error {
		existing, c, err := s.readGet(key)
		if err == nil {
			var previous nativeEffectIdentity
			err = json.Unmarshal(existing, &previous)
			c.Close()
			if err != nil {
				return err
			}
			if previous.Digest != digest {
				return errNativeEffectsReplay
			}
			out = ReportEffect{Sequence: previous.Sequence, Identity: e.Identity, Pages: previous.Pages}
			return errSpineAlreadyCommitted
		}
		if !errors.Is(err, pebble.ErrNotFound) {
			return err
		}
		sequence := view.Next
		var pages []uint64
		if len(e.Work) > 0 {
			added, err := s.prepareAppend(view, batch, "effect-"+fmt.Sprintf("%x", identity[:]), e.Work)
			if err != nil {
				return err
			}
			if view.Next == sequence {
				return errors.New("native identity missing for existing payload")
			}
			for _, page := range added {
				pages = append(pages, page.Sequence)
			}
		} else {
			if view.Next == 0 || view.Next >= 1<<56 {
				return errors.New("native effect sequence exhausted")
			}
			view.Next++
		}
		out = ReportEffect{Sequence: sequence, Identity: e.Identity, Pages: pages, Edges: e.Edges, Record: e.Record, Visited: e.Visited, Repeated: e.Repeated}
		if e.Routing != nil {
			if err := s.prepareRouting(view, batch, e.Routing); err != nil {
				return err
			}
		}
		if e.AccountURLs {
			out.AccountURLs = true
			if err := batch.Set([]byte("native-url/projected"), []byte{1}, nil); err != nil {
				return err
			}
			observations := nativeAccountingObservations(e)
			if err := s.prepareURLObservationsAt(view, batch, observations, sequence, func(change report.URLTransition) { out.URLChanges = append(out.URLChanges, change) }); err != nil {
				return err
			}
		}
		if e.Terminal != nil {
			terminalWork, err := s.prepareTerminalScheduling(view, e.Terminal.Work)
			if err != nil {
				return err
			}
			if err := s.prepareFinishAnalysis(view, batch, e.Terminal.Work); err != nil {
				return err
			}
			policy := *s.lifecyclePolicy.Load()
			if e.Terminal.Excluded {
				policy.RevisitAfter = 0
			}
			if !e.Terminal.Unavailable {
				anchor := int64(0)
				if e.Terminal.OwnerClock {
					anchor = s.clockNow().UnixNano()
					if anchor < 1 {
						return errors.New("positive owner retention observation required")
					}
				}
				if err := s.prepareTerminalState(view, batch, e.Identity, terminalWork, e.Terminal.At, e.Record.Outcome != "success", e.Terminal.Excluded, policy, anchor); err != nil && !errors.Is(err, errSpineAlreadyCommitted) {
					return err
				}
			}
		}
		payload, err := json.Marshal(out)
		if err != nil {
			return err
		}
		receipt, err := json.Marshal(nativeEffectIdentity{Digest: digest, Sequence: sequence, Pages: pages})
		if err != nil {
			return err
		}
		if err = batch.Set(spineKey('e', sequence), payload, nil); err != nil {
			return err
		}
		if err = batch.Set(key, receipt, nil); err != nil {
			return err
		}
		// Older resident-spine-2 binaries must refuse this durability model.
		if e.Routing != nil {
			return s.requireFormat(batch, 11)
		}
		if len(e.Repeated) > 0 {
			return s.requireFormat(batch, 6)
		}
		return s.requireFormat(batch, 3)
	}}
	return request, refs, &out, nil
}
func (s *SpineStore) ReportEffects(ctx context.Context, after uint64, limit int) ([]ReportEffect, error) {
	if limit < 1 || limit > 128 {
		return nil, errors.New("bounded native projection read required")
	}
	if after == ^uint64(0) {
		return nil, nil
	}
	view, err := s.acquireView()
	if err != nil {
		return nil, err
	}
	defer view.reader.release()
	iter, err := view.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: spineKey('e', after+1), UpperBound: []byte{'f'}})
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	var out []ReportEffect
	total := 0
	for iter.First(); iter.Valid() && len(out) < limit; iter.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !bytes.HasPrefix(iter.Key(), []byte{'e'}) {
			break
		}
		total += len(iter.Value())
		if total > 8<<20 {
			if len(out) == 0 {
				return nil, errors.New("oversized native projection event")
			}
			break
		}
		var e ReportEffect
		if err = json.Unmarshal(iter.Value(), &e); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, iter.Error()
}

// Combine scheduling and response facts for an identical destination in this
// input. The owner still rechecks its authoritative receipt once; URI aliases
// retain the ordinary normalized fallback instead of assuming equivalence.
func nativeAccountingObservations(e NativeEffects) []nativeURLObservation {
	out := make([]nativeURLObservation, 0, len(e.Edges)+len(e.Visited)+1)
	remaining := e.Record != nil && e.Record.URI != ""
	mark := func(uri string) bool {
		if remaining && uri == e.Record.URI {
			remaining = false
			return true
		}
		return false
	}
	for _, edge := range e.Edges {
		out = append(out, nativeURLObservation{URI: edge.URI, TerminalSeen: mark(edge.URI)})
	}
	for _, uri := range e.Visited {
		out = append(out, nativeURLObservation{URI: uri, Responded: true, TerminalSeen: mark(uri)})
	}
	if remaining {
		out = append(out, nativeURLObservation{URI: e.Record.URI, TerminalSeen: true})
	}
	return out
}
