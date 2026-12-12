package frontiercodec

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"strings"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
)

var ErrRepeatedEventMigration = errors.New("family requires explicit conversion to event ownership")
var ErrRepeatedEventMismatch = errors.New("observation does not qualify for selected repeated family")

// RepeatedOwnerEvent is bounded derived evidence, not a worker message. The
// source owner pins Identity/FamilyID before delivery to the family owner.
// Profiles contain hashes, URLs and timestamps; never page text or n-grams.
type RepeatedOwnerEvent struct {
	// Resolved is a scheduling hint from the live bounded family lookup. It
	// does not change observation identity, similarity checks, or evidence.
	// New proposals and callers without the hint retain reconciliation.
	Resolved bool `json:",omitempty"`
	Identity string
	FamilyID string
	Settings repetition.Settings
	Profile  repetition.Profile
}

type RepeatedOwnerTransition struct {
	State      repetition.FamilyState
	Mutations  []Mutation
	References []string
	Replay     bool
}

type repeatedOwnerReceipt struct{ URI, Digest string }
type repeatedOwnerMode struct {
	Version   int
	Structure []uint64
}
type repeatedOwnerObservation struct {
	Profile  repetition.Profile `json:"profile"`
	Delivery string             `json:"delivery"`
}

func repeatedEventReference(epoch, canonical, identity string) string {
	return familyHash([]byte(epoch + "\x00" + canonical + "\x00" + identity))
}

// PrepareRepeatedOwnerEvent operates on one selected family's owner view. It
// never reads another shard, allocates global IDs, takes locks, or acknowledges
// the source. The caller commits all effects synchronously before replying.
func PrepareRepeatedOwnerEvent(ctx context.Context, reader Reader, input RepeatedOwnerEvent) (RepeatedOwnerTransition, error) {
	if reader == nil || input.Identity == "" || len(input.Identity) > 512 {
		return RepeatedOwnerTransition{}, errors.New("family owner reader and bounded event identity required")
	}
	if err := ctx.Err(); err != nil {
		return RepeatedOwnerTransition{}, err
	}
	if err := input.Settings.Validate(); err != nil {
		return RepeatedOwnerTransition{}, err
	}
	if input.Settings.Mode == "off" {
		return RepeatedOwnerTransition{}, errors.New("repeated-page observation is disabled")
	}
	p := input.Profile
	if _, err := protection.NormalizeDestination(p.URI); err != nil || p.Site == "" || site.Key(p.URI) != p.Site {
		return RepeatedOwnerTransition{}, errors.New("event profile has invalid site ownership")
	}
	for _, raw := range []string{p.URI, p.RequestedURI} {
		if raw != "" {
			u, err := url.Parse(raw)
			if err != nil || u.User != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
				return RepeatedOwnerTransition{}, errors.New("profile locations must be credential-free HTTP(S) URLs")
			}
		}
	}
	if len(p.Structure) != 64 || len(p.Text) == 0 || len(p.Text) > 128 || len(p.Destinations) == 0 || len(p.Destinations) > input.Settings.MaxDestinations {
		return RepeatedOwnerTransition{}, errors.New("event profile is ineligible or exceeds fingerprint bounds")
	}
	if raw, err := hex.DecodeString(input.FamilyID); err != nil || len(raw) != 32 {
		return RepeatedOwnerTransition{}, errors.New("selected repeated family ID must be a fingerprint digest")
	}
	epoch := repetition.SettingsEpoch(input.Settings)
	encoded, err := json.Marshal(struct {
		Identity, FamilyID, Epoch string
		Profile                   repetition.Profile
	}{input.Identity, input.FamilyID, epoch, p})
	if err != nil {
		return RepeatedOwnerTransition{}, err
	}
	digest := familyHash(encoded)
	key := "repeated/family/" + input.FamilyID
	prefix := familyPrefix(key)
	ref := repeatedEventReference(epoch, p.Site, input.Identity)
	receiptKey := []byte("native/repeated-event-receipt/" + p.Site + "/" + input.FamilyID + "/" + ref)
	engine := evidenceCodecReader{reader}
	buffer := newBufferedEngine(engine)
	modeKey := []byte("native/repeated-event-mode/" + input.FamilyID)
	mode, modeErr := reader.Get(ctx, modeKey)
	if modeErr != nil && !errors.Is(modeErr, ErrNotFound) {
		return RepeatedOwnerTransition{}, modeErr
	}
	var ownerMode repeatedOwnerMode
	if modeErr == nil {
		if err := json.Unmarshal(mode, &ownerMode); err != nil {
			return RepeatedOwnerTransition{}, err
		}
		if ownerMode.Version != 1 || len(ownerMode.Structure) != 64 {
			return RepeatedOwnerTransition{}, errors.New("unsupported repeated owner event format")
		}
	}
	state, previous, err := (repeatedFramesStore{engine}).Load(ctx, key)
	fresh := errors.Is(err, ErrNotFound)
	if err != nil && !fresh {
		return RepeatedOwnerTransition{}, err
	}
	if !fresh && modeErr != nil {
		return RepeatedOwnerTransition{}, ErrRepeatedEventMigration
	}
	if !fresh && !equalU64(ownerMode.Structure, state.Prototype.Structure) {
		return RepeatedOwnerTransition{}, errors.New("repeated owner index signature changed")
	}
	if raw, err := reader.Get(ctx, receiptKey); err == nil {
		var old repeatedOwnerReceipt
		if err := json.Unmarshal(raw, &old); err != nil {
			return RepeatedOwnerTransition{}, err
		}
		if old.URI != p.URI || old.Digest != digest {
			return RepeatedOwnerTransition{}, errors.New("repeated owner event replay changed payload")
		}
		return RepeatedOwnerTransition{State: state, Replay: true}, nil
	} else if !errors.Is(err, ErrNotFound) {
		return RepeatedOwnerTransition{}, err
	}
	if fresh {
		if input.FamilyID != repetition.ProfileFamilyID(p) {
			return RepeatedOwnerTransition{}, errors.New("new family must use its exact profile identity")
		}
		state = repetition.FamilyState{Family: repetition.Family{ID: input.FamilyID, Representative: p.URI, Measurements: repetition.Measurement{Structure: 1, Text: 1, Destinations: 1}}, Prototype: p}
		previous = ""
	} else {
		if state.ID != input.FamilyID {
			return RepeatedOwnerTransition{}, errors.New("family identity differs from its owner key")
		}
		measurement := repetition.Compare(p, state.Prototype)
		if !measurement.Qualifies(input.Settings) {
			return RepeatedOwnerTransition{}, ErrRepeatedEventMismatch
		}
		state.Measurements = measurement
	}
	oldState := cloneRepeatedFamily(state)
	oldActive := state.Epoch == epoch && state.Confirmed && !state.Exempt
	oldSites := state.Sites
	// References in the compact frame identify a delivery, not the request ID:
	// retries/revisits remain distinct even if a request identity is reused.
	hasLegacy := false
	for _, previous := range state.Evidence {
		if strings.HasPrefix(previous.Event, legacyObservationPrefix) {
			hasLegacy = true
			break
		}
	}
	if hasLegacy {
		legacyRef, _ := legacyObservationReference(p.Site, repetition.Observation{URI: p.URI, Event: p.Event, Timestamp: p.Timestamp, QueuedAt: p.QueuedAt})
		evidence := state.Evidence[:0]
		for _, previous := range state.Evidence {
			if previous.Event != legacyRef {
				evidence = append(evidence, previous)
			}
		}
		state.Evidence = evidence
	}
	observation := p
	observation.Event = ref
	state = repetition.ObserveFamily(state, observation, epoch, input.Settings)
	memberKey := []byte("repeated/member/" + input.FamilyID + "/" + p.Site)
	member, err := reader.Get(ctx, memberKey)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return RepeatedOwnerTransition{}, err
	}
	if state.Epoch == oldState.Epoch {
		state.Sites = oldSites
	}
	var memberEpoch string
	if err == nil {
		if err := json.Unmarshal(member, &memberEpoch); err != nil {
			return RepeatedOwnerTransition{}, err
		}
	}
	if fresh || oldState.Epoch != epoch || memberEpoch != epoch {
		state.Sites++
		encodedEpoch, _ := json.Marshal(epoch)
		if err := buffer.Commit(ctx, []Mutation{{Record: Record{Key: memberKey, Value: encodedEpoch}}}); err != nil {
			return RepeatedOwnerTransition{}, err
		}
	}
	kept := map[string]bool{}
	retained := false
	for _, e := range state.Evidence {
		kept[e.Event] = true
		if e.Event == ref {
			retained = true
		}
	}
	if retained {
		value, err := json.Marshal(repeatedOwnerObservation{Profile: p, Delivery: input.Identity})
		if err != nil {
			return RepeatedOwnerTransition{}, err
		}
		observationKey := []byte(prefix + "observation/" + ref)
		if prior, err := reader.Get(ctx, observationKey); err == nil && !bytes.Equal(prior, value) {
			return RepeatedOwnerTransition{}, errors.New("family observation identity collision")
		} else if err != nil && !errors.Is(err, ErrNotFound) {
			return RepeatedOwnerTransition{}, err
		}
		if err := buffer.Commit(ctx, []Mutation{{Record: Record{Key: observationKey, Value: value}}}); err != nil {
			return RepeatedOwnerTransition{}, err
		}
	}
	var retired []string
	for _, e := range oldState.Evidence {
		if !kept[e.Event] {
			retired = append(retired, e.Event)
		}
	}
	if _, err := (repeatedFramesStore{buffer}).applyOwner(ctx, key, state, previous, "owner-event/"+ref); err != nil {
		return RepeatedOwnerTransition{}, err
	}
	directory, _ := json.Marshal(key)
	receipt, _ := json.Marshal(repeatedOwnerReceipt{URI: p.URI, Digest: digest})
	changes := []Mutation{{Record: Record{Key: familyDirectoryKey(key), Value: directory}}, {Record: Record{Key: receiptKey, Value: receipt}}}
	if retained && (!input.Resolved || oldState.Epoch != state.Epoch) {
		job, err := ReadRepeatedOwnerReconcileJob(ctx, buffer, input.FamilyID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return RepeatedOwnerTransition{}, err
		}
		if errors.Is(err, ErrNotFound) || oldState.Epoch != state.Epoch {
			job = RepeatedOwnerReconcileJob{Generation: ref}
		} else {
			// New live input already has its own source-delivery path. Preserve
			// progress through older evidence and coalesce a follow-up pass for
			// observations inserted behind its hash cursor.
			job.Pending = ref
		}
		pending, _ := json.Marshal(job)
		changes = append(changes, Mutation{Record: Record{Key: []byte("native/repeated-event-reconcile/" + input.FamilyID), Value: pending}})
	}
	if fresh {
		modeValue, _ := json.Marshal(repeatedOwnerMode{Version: 1, Structure: state.Prototype.Structure})
		changes = append(changes, Mutation{Record: Record{Key: modeKey, Value: modeValue}})
		for _, band := range trap.BandPrefixes("native/repeated-event-band/", state.Prototype.Structure) {
			changes = append(changes, Mutation{Record: Record{Key: append(band, []byte(input.FamilyID)...), Value: []byte("true")}})
		}
	}
	if len(buffer.writes)+len(changes)+len(retired) < 127 {
		for _, token := range retired {
			changes = append(changes, Mutation{Record: Record{Key: []byte(prefix + "observation/" + token)}, Delete: true})
		}
	} else if len(retired) > 0 {
		gc, _ := json.Marshal(familyGarbage{Parts: retired, RecordPrefix: "observation/"})
		changes = append(changes, Mutation{Record: Record{Key: []byte(prefix + "gc/owner-event-" + ref), Value: gc}})
		changes = append(changes, Mutation{Record: Record{Key: []byte("native/repeated-event-gc/" + input.FamilyID), Value: []byte("true")}})
	}
	if err := buffer.Commit(ctx, changes); err != nil {
		return RepeatedOwnerTransition{}, err
	}
	if oldActive != (state.Confirmed && !state.Exempt) {
		if err := incrementNative(ctx, buffer, "native/evidence-routing"); err != nil {
			return RepeatedOwnerTransition{}, err
		}
	}
	out := RepeatedOwnerTransition{State: state}
	refs := newEvidenceReferences(nil)
	for _, row := range buffer.writes {
		out.Mutations = append(out.Mutations, row)
		if err := refs.visit(row); err != nil {
			return RepeatedOwnerTransition{}, err
		}
	}
	// Unchanged prototype/evidence can still be referenced by the new head.
	repeatedFrameReferences(state, refs.add)
	out.References = refs.sorted()
	sort.Slice(out.Mutations, func(i, j int) bool { return bytes.Compare(out.Mutations[i].Key, out.Mutations[j].Key) < 0 })
	if len(out.Mutations) > 128 {
		return RepeatedOwnerTransition{}, errors.New("repeated event exceeds bounded transaction")
	}
	if err := ctx.Err(); err != nil {
		return RepeatedOwnerTransition{}, err
	}
	return out, nil
}

func ReadRepeatedOwnerCandidate(ctx context.Context, reader Reader, id string) (repetition.FamilyState, error) {
	if reader == nil {
		return repetition.FamilyState{}, errors.New("family owner candidate reader required")
	}
	raw, err := reader.Get(ctx, []byte("native/repeated-event-mode/"+id))
	if err != nil {
		return repetition.FamilyState{}, err
	}
	var mode repeatedOwnerMode
	if err := json.Unmarshal(raw, &mode); err != nil {
		return repetition.FamilyState{}, err
	}
	if mode.Version != 1 || len(mode.Structure) != 64 {
		return repetition.FamilyState{}, errors.New("unsupported repeated owner lookup mode")
	}
	f, err := (repeatedFramesStore{evidenceCodecReader{reader}}).Candidate(ctx, "repeated/family/"+id)
	if err != nil {
		return repetition.FamilyState{}, err
	}
	if f.ID != id || !equalU64(mode.Structure, f.Prototype.Structure) {
		return repetition.FamilyState{}, errors.New("repeated owner candidate changed identity")
	}
	return f, nil
}

// ReadRepeatedOwnerState is for bounded administrative inspection, not the
// candidate lookup path. Candidate intentionally omits measurements and the
// observation window; this reads the committed frame after validating its mode.
func ReadRepeatedOwnerState(ctx context.Context, reader Reader, id string) (repetition.FamilyState, error) {
	if _, err := ReadRepeatedOwnerCandidate(ctx, reader, id); err != nil {
		return repetition.FamilyState{}, err
	}
	f, _, err := (repeatedFramesStore{evidenceCodecReader{reader}}).Load(ctx, "repeated/family/"+id)
	if err != nil {
		return repetition.FamilyState{}, err
	}
	if f.ID != id || len(f.Evidence) > 1000 {
		return repetition.FamilyState{}, errors.New("invalid bounded family inspection frame")
	}
	return f, nil
}

// Bounded profile references support reconciliation without bodies or another
// fetch. The frame, event identity, URI/site and original receipt must agree.
// RepeatedOwnerObservation retains the original delivery identity when an
// observation is reconciled into another owner. Reference is the source frame
// cursor, not a request ID or an offset into a mutable window.
type RepeatedOwnerObservation struct {
	Unavailable bool
	Imported    bool
	Reference   string
	Delivery    string
	Profile     repetition.Profile
	Epoch       string
	Exempt      bool
}

func readRepeatedOwnerObservation(ctx context.Context, reader Reader, id string, f repetition.FamilyState, e repetition.Evidence) (RepeatedOwnerObservation, error) {
	if strings.HasPrefix(e.Event, legacyObservationPrefix) {
		p, err := legacyObservationProfile(e.Event)
		if err != nil {
			return RepeatedOwnerObservation{}, err
		}
		if p.URI != e.URI || p.Site != e.Site || p.Timestamp != e.Timestamp || p.QueuedAt != e.QueuedAt {
			return RepeatedOwnerObservation{}, errors.New("legacy observation changed identity")
		}
		available := f.Prototype.URI == p.URI && f.Prototype.Site == p.Site && f.Prototype.Event == p.Event && f.Prototype.Timestamp == p.Timestamp && f.Prototype.QueuedAt == p.QueuedAt && len(f.Prototype.Structure) == 64 && len(f.Prototype.Text) > 0 && len(f.Prototype.Destinations) > 0
		if available {
			p = f.Prototype
		}
		return RepeatedOwnerObservation{Imported: true, Unavailable: !available, Reference: e.Event, Profile: p, Epoch: f.Epoch, Exempt: f.Exempt}, nil
	}

	raw, err := reader.Get(ctx, []byte(familyPrefix("repeated/family/"+id)+"observation/"+e.Event))
	if err != nil {
		return RepeatedOwnerObservation{}, err
	}
	var observation repeatedOwnerObservation
	if err := json.Unmarshal(raw, &observation); err != nil {
		return RepeatedOwnerObservation{}, err
	}
	p := observation.Profile
	if p.URI != e.URI || p.Site != e.Site || p.Timestamp != e.Timestamp || p.QueuedAt != e.QueuedAt || repeatedEventReference(f.Epoch, p.Site, observation.Delivery) != e.Event {
		return RepeatedOwnerObservation{}, errors.New("family observation reference changed identity")
	}
	receipt, err := reader.Get(ctx, []byte("native/repeated-event-receipt/"+p.Site+"/"+id+"/"+e.Event))
	if err != nil {
		return RepeatedOwnerObservation{}, err
	}
	var stored repeatedOwnerReceipt
	if err := json.Unmarshal(receipt, &stored); err != nil {
		return RepeatedOwnerObservation{}, err
	}
	payload, err := json.Marshal(struct {
		Identity, FamilyID, Epoch string
		Profile                   repetition.Profile
	}{observation.Delivery, id, f.Epoch, p})
	if err != nil {
		return RepeatedOwnerObservation{}, err
	}
	if stored.URI != p.URI || stored.Digest != familyHash(payload) {
		return RepeatedOwnerObservation{}, errors.New("family observation differs from durable receipt")
	}
	return RepeatedOwnerObservation{Reference: e.Event, Delivery: observation.Delivery, Profile: p, Epoch: f.Epoch, Exempt: f.Exempt}, nil
}

func ReadRepeatedOwnerProfiles(ctx context.Context, reader Reader, id string) ([]repetition.Profile, error) {
	f, _, err := (repeatedFramesStore{evidenceCodecReader{reader}}).Load(ctx, "repeated/family/"+id)
	if err != nil {
		return nil, err
	}
	if len(f.Evidence) > 1000 {
		return nil, errors.New("repeated owner window exceeds bound")
	}
	profiles := make([]repetition.Profile, 0, len(f.Evidence))
	for _, e := range f.Evidence {
		observation, err := readRepeatedOwnerObservation(ctx, reader, id, f, e)
		if err != nil {
			return nil, err
		}
		if observation.Unavailable {
			return nil, errors.New("legacy observation profile unavailable")
		}
		profiles = append(profiles, observation.Profile)
	}
	return profiles, nil
}

// NextRepeatedOwnerObservation reads one checked profile from a bounded current
// frame. Deleted cursors need not exist. New observations behind the cursor
// belong to a later pass; done describes this pinned window only.
func NextRepeatedOwnerObservation(ctx context.Context, reader Reader, id, after string) (RepeatedOwnerObservation, bool, error) {
	f, err := ReadRepeatedOwnerCandidate(ctx, reader, id)
	if err != nil {
		return RepeatedOwnerObservation{}, false, err
	}
	// Candidate omits the evidence window; load the bounded frame once.
	f, _, err = (repeatedFramesStore{evidenceCodecReader{reader}}).Load(ctx, "repeated/family/"+id)
	if err != nil {
		return RepeatedOwnerObservation{}, false, err
	}
	if len(f.Evidence) > 1000 {
		return RepeatedOwnerObservation{}, false, errors.New("repeated owner window exceeds bound")
	}
	var next *repetition.Evidence
	for i := range f.Evidence {
		e := &f.Evidence[i]
		if e.Event > after && (next == nil || e.Event < next.Event) {
			next = e
		}
	}
	if next == nil {
		return RepeatedOwnerObservation{}, true, ctx.Err()
	}
	observation, err := readRepeatedOwnerObservation(ctx, reader, id, f, *next)
	return observation, false, err
}

// One resumable maintenance turn. The directory avoids scanning retained
// families to discover work. Its deletion shares the last bounded commit.
func PrepareRepeatedOwnerCollection(ctx context.Context, reader Reader, familyID string) ([]Mutation, int, bool, error) {
	if reader == nil {
		return nil, 0, false, errors.New("pinned repeated owner collection reader required")
	}
	if id, err := hex.DecodeString(familyID); err != nil || len(id) != 32 {
		return nil, 0, false, errors.New("invalid repeated owner collection identity")
	}
	key := "repeated/family/" + familyID
	directory := []byte("native/repeated-event-gc/" + familyID)
	if _, err := reader.Get(ctx, directory); errors.Is(err, ErrNotFound) {
		return nil, 0, true, nil
	} else if err != nil {
		return nil, 0, false, err
	}
	buffer := newBufferedEngine(evidenceCodecReader{reader})
	n, err := (FamilyParts{buffer}).collect(ctx, key, 125)
	if err != nil {
		return nil, 0, false, err
	}
	remaining, err := buffer.Scan(ctx, []byte(familyPrefix(key)+"gc/"), nil, 1)
	if err != nil {
		return nil, 0, false, err
	}
	done := len(remaining) == 0
	if done {
		if err := buffer.Commit(ctx, []Mutation{{Record: Record{Key: directory}, Delete: true}}); err != nil {
			return nil, 0, false, err
		}
	}
	var rows []Mutation
	for _, row := range buffer.writes {
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return bytes.Compare(rows[i].Key, rows[j].Key) < 0 })
	if len(rows) > 127 {
		return nil, 0, false, errors.New("repeated collection exceeds transaction budget")
	}
	return rows, n, done, ctx.Err()
}

// Arrivals do not rewind an active pass. Pending coalesces a follow-up pass;
// generation and cursor fence acknowledgments of the current pass.
type RepeatedOwnerReconcileJob struct {
	Generation string
	Cursor     string
	Pending    string `json:",omitempty"`
}

func ReadRepeatedOwnerReconcileJob(ctx context.Context, reader Reader, id string) (RepeatedOwnerReconcileJob, error) {
	raw, err := reader.Get(ctx, []byte("native/repeated-event-reconcile/"+id))
	if err != nil {
		return RepeatedOwnerReconcileJob{}, err
	}
	var job RepeatedOwnerReconcileJob
	if err := json.Unmarshal(raw, &job); err != nil {
		return job, err
	}
	if value, err := hex.DecodeString(job.Generation); err != nil || len(value) != 32 {
		return job, errors.New("invalid repeated reconciliation generation")
	}
	if job.Cursor != "" {
		if !validRepeatedObservationCursor(job.Cursor) {
			return job, errors.New("invalid repeated reconciliation cursor")
		}
	}
	if job.Pending != "" {
		if value, err := hex.DecodeString(job.Pending); err != nil || len(value) != 32 {
			return job, errors.New("invalid repeated reconciliation pending generation")
		}
	}
	return job, nil
}

// The destination commit happens first. This source acknowledgment cannot
// advance a newer generation or revive a deleted job after protection cleanup.
func PrepareRepeatedOwnerReconcileAck(ctx context.Context, reader Reader, id string, expected RepeatedOwnerReconcileJob, cursor string, done bool) ([]Mutation, bool, error) {
	current, err := ReadRepeatedOwnerReconcileJob(ctx, reader, id)
	if errors.Is(err, ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if current.Generation != expected.Generation || current.Cursor != expected.Cursor {
		return nil, false, nil
	}
	if !done && cursor <= current.Cursor {
		return nil, false, errors.New("reconciliation cursor did not advance")
	}
	key := []byte("native/repeated-event-reconcile/" + id)
	if done {
		if current.Pending == "" {
			return []Mutation{{Record: Record{Key: key}, Delete: true}}, true, nil
		}
		current = RepeatedOwnerReconcileJob{Generation: current.Pending}
		raw, _ := json.Marshal(current)
		return []Mutation{{Record: Record{Key: key, Value: raw}}}, true, nil
	}
	if !validRepeatedObservationCursor(cursor) {
		return nil, false, errors.New("invalid reconciliation acknowledgment cursor")
	}
	current.Cursor = cursor
	raw, _ := json.Marshal(current)
	return []Mutation{{Record: Record{Key: key, Value: raw}}}, true, nil
}
