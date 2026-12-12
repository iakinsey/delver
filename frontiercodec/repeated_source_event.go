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

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/site"
)

// Source windows belong to the canonical-site owner, independently of family
// placement. Family assignment may converge without pretending distinct
// subdomains constitute independent supporting sites.
type RepeatedSourceEvent struct {
	AdmissionRepeated bool
	Identity          string
	FamilyID          string
	Reason            string
	Profile           repetition.Profile
	Settings          repetition.Settings
}
type RepeatedSourceTransition struct {
	AdmissionRepeated bool
	State             repetition.SiteState
	Hosts             []repetition.Host
	Mutations         []Mutation
	References        []string
	Replay            bool
}
type repeatedSourceReceipt struct {
	URI, Digest, Family, Reason string
	Repeated                    bool
}

func PrepareRepeatedSourceEvent(ctx context.Context, reader Reader, input RepeatedSourceEvent) (RepeatedSourceTransition, error) {
	var out RepeatedSourceTransition
	if reader == nil || input.Identity == "" || len(input.Identity) > 512 {
		return out, errors.New("source owner and bounded delivery identity required")
	}
	if err := input.Settings.Validate(); err != nil {
		return out, err
	}
	if input.Settings.Mode == "off" {
		return out, errors.New("repeated-page observation is disabled")
	}
	p := input.Profile
	if p.Site == "" || p.Site != site.Key(p.URI) {
		return out, errors.New("source profile has invalid site ownership")
	}
	for _, raw := range []string{p.URI, p.RequestedURI} {
		if raw != "" {
			u, err := url.Parse(raw)
			if err != nil || u.User != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
				return out, errors.New("source locations must be credential-free HTTP(S) URLs")
			}
		}
	}
	if input.Reason == "" {
		if len(p.Structure) != 64 || len(p.Text) == 0 || len(p.Destinations) == 0 {
			return out, errors.New("eligible source requires complete fingerprints")
		}
		if id, err := hex.DecodeString(input.FamilyID); err != nil || len(id) != 32 {
			return out, errors.New("eligible source requires a selected family")
		}
	} else if input.FamilyID != "" {
		return out, errors.New("unclassified source cannot assign a family")
	}
	if len(input.Reason) > 128 || len(p.Structure) > 64 || len(p.Text) > 128 || len(p.Destinations) > input.Settings.MaxDestinations {
		return out, errors.New("source evidence exceeds bounds")
	}
	epoch := repetition.SettingsEpoch(input.Settings)
	ref := repeatedEventReference(epoch, p.Site, input.Identity)
	key := []byte("repeated/site/" + p.Site)
	receiptKey := []byte("native/repeated-source-receipt/" + p.Site + "/" + ref)
	payload, err := json.Marshal(struct {
		Profile repetition.Profile
		Reason  string
	}{p, input.Reason})
	if err != nil {
		return out, err
	}
	digest := familyHash(payload)
	var state repetition.SiteState
	if raw, err := reader.Get(ctx, key); err == nil {
		if err := json.Unmarshal(raw, &state); err != nil {
			return out, err
		}
	} else if !errors.Is(err, ErrNotFound) {
		return out, err
	}
	if len(state.Window) > 1000 {
		return out, errors.New("source observation window exceeds bound")
	}
	previous := append([]repetition.Observation(nil), state.Window...)
	var receipt repeatedSourceReceipt
	seen := false
	if raw, err := reader.Get(ctx, receiptKey); err == nil {
		if err := json.Unmarshal(raw, &receipt); err != nil {
			return out, err
		}
		if receipt.URI != p.URI || receipt.Digest != digest {
			return out, errors.New("source delivery replay changed payload")
		}
		seen = true
		if receipt.Family == input.FamilyID {
			out.State = state
			out.AdmissionRepeated = receipt.Repeated
			out.Replay = true
			return out, ctx.Err()
		}
		// Convergence is directed, never an oscillating prototype preference. A
		// changed policy has a different epoch and requires explicit reassessment.
		if receipt.Family == "" || input.FamilyID == "" || input.FamilyID >= receipt.Family {
			return out, errors.New("source assignment did not converge toward a canonical family")
		}
	} else if !errors.Is(err, ErrNotFound) {
		return out, err
	}
	if state.Epoch != epoch {
		state = repetition.SiteState{Host: repetition.Host{Site: p.Site, Epoch: epoch}}
	}
	legacyRef := ""
	for _, o := range state.Window {
		if strings.HasPrefix(o.Event, legacyObservationPrefix) {
			legacyRef, _ = legacyObservationReference(p.Site, repetition.Observation{URI: p.URI, Event: p.Event, Timestamp: p.Timestamp, QueuedAt: p.QueuedAt})
			break
		}
	}
	found := false
	for i := range state.Window {
		if legacyRef != "" && state.Window[i].Event == legacyRef {
			state.Window[i].Event = ref
		}
		if state.Window[i].Event == ref {
			state.Window[i].Family = input.FamilyID
			found = true
			break
		}
	}
	newerPage := false
	for _, o := range state.Window {
		if o.URI == p.URI && (o.Timestamp > p.Timestamp || o.Timestamp == p.Timestamp && o.QueuedAt > p.QueuedAt) {
			newerPage = true
			break
		}
	}
	if !seen && !found && !newerPage && input.Reason != "unsuccessful" && input.Reason != "invalid_uri" && input.Reason != "invalid_effective_uri" {
		state.Window = append(state.Window, repetition.Observation{URI: p.URI, Reason: input.Reason, Eligible: input.Reason == "", Event: ref, Family: input.FamilyID, Timestamp: p.Timestamp, QueuedAt: p.QueuedAt})
	}
	sort.SliceStable(state.Window, func(i, j int) bool {
		a, b := state.Window[i], state.Window[j]
		if a.Timestamp != b.Timestamp {
			return a.Timestamp < b.Timestamp
		}
		if a.QueuedAt != b.QueuedAt {
			return a.QueuedAt < b.QueuedAt
		}
		return a.Event < b.Event
	})
	if len(state.Window) > input.Settings.SiteWindow {
		state.Window = state.Window[len(state.Window)-input.Settings.SiteWindow:]
	}
	// Old replay/assignment outside the retained window never reintroduces it.
	state.Site = p.Site
	state.Epoch = epoch
	state.Samples = len(state.Window)
	state.Eligible = 0
	state.Family = ""
	state.Dominance = 0
	counts := map[string]int{}
	for _, o := range state.Window {
		if o.Eligible {
			state.Eligible++
			if o.Family != "" {
				counts[o.Family]++
			}
		}
	}
	if len(state.Window) > 0 {
		last := state.Window[len(state.Window)-1]
		state.URI = last.URI
		state.Reason = last.Reason
	}
	for id, n := range counts {
		ratio := float64(n) / float64(max(1, state.Eligible))
		if ratio >= input.Settings.HostDominance && (ratio > state.Dominance || ratio == state.Dominance && id < state.Family) {
			state.Family = id
			state.Dominance = ratio
		}
	}
	routing := frontier.BuildHostRouting(state.Window, p.Site, epoch, input.Settings)
	names := map[string]string{}
	if u, err := url.Parse(p.URI); err == nil {
		names[u.Hostname()] = p.URI
	}
	retained := map[string]bool{}
	for _, o := range state.Window {
		retained[o.Event] = true
	}
	for _, o := range previous {
		if !retained[o.Event] {
			u, _ := url.Parse(o.URI)
			if u != nil {
				names[u.Hostname()] = o.URI
			}
		}
	}
	for name, uri := range names {
		if name != "" {
			out.Hosts = append(out.Hosts, frontier.RepeatedHostMembership(state.Window, uri, p.Site, epoch, input.Settings))
		}
	}
	sort.Slice(out.Hosts, func(i, j int) bool { return out.Hosts[i].Host < out.Hosts[j].Host })
	out.AdmissionRepeated = receipt.Repeated
	if !seen {
		member := frontier.RepeatedHostMembership(state.Window, p.URI, p.Site, epoch, input.Settings)
		out.AdmissionRepeated = input.AdmissionRepeated && input.Reason == "" && member.Family == input.FamilyID
	}
	raw, _ := json.Marshal(state)
	routingRaw, _ := json.Marshal(routing)
	receiptRaw, _ := json.Marshal(repeatedSourceReceipt{URI: p.URI, Digest: digest, Family: input.FamilyID, Reason: input.Reason, Repeated: out.AdmissionRepeated})
	out.Mutations = []Mutation{{Record: Record{Key: key, Value: raw}}, {Record: Record{Key: receiptKey, Value: receiptRaw}}, {Record: Record{Key: []byte("native/repeated-host-routing/" + p.Site), Value: routingRaw}}}
	refs := newEvidenceReferences(nil)
	refs.add(p.URI)
	refs.add(p.RequestedURI)
	for _, m := range out.Mutations {
		if err := refs.visit(m); err != nil {
			return RepeatedSourceTransition{}, err
		}
	}
	out.References = refs.sorted()
	out.State = state
	sort.Slice(out.Mutations, func(i, j int) bool { return bytes.Compare(out.Mutations[i].Key, out.Mutations[j].Key) < 0 })
	return out, ctx.Err()
}

// A replay checks the original payload but returns the first publication's
// priority, even if family confirmation changed while the delivery was retried.
// Family assignment can converge separately without changing delivery identity.
type RepeatedSourceReplay struct {
	Found, Repeated  bool
	FamilyID, Reason string
}

func ReadRepeatedSourceReplay(ctx context.Context, reader Reader, identity string, p repetition.Profile, settings repetition.Settings) (RepeatedSourceReplay, error) {
	var out RepeatedSourceReplay
	if err := settings.Validate(); err != nil {
		return out, err
	}
	ref := repeatedEventReference(repetition.SettingsEpoch(settings), p.Site, identity)
	raw, err := reader.Get(ctx, []byte("native/repeated-source-receipt/"+p.Site+"/"+ref))
	if errors.Is(err, ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	var receipt repeatedSourceReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return out, err
	}
	payload, err := json.Marshal(struct {
		Profile repetition.Profile
		Reason  string
	}{p, receipt.Reason})
	if err != nil {
		return out, err
	}
	if receipt.URI != p.URI || receipt.Digest != familyHash(payload) {
		return out, errors.New("source delivery replay changed payload")
	}
	return RepeatedSourceReplay{Found: true, Repeated: receipt.Repeated, FamilyID: receipt.Family, Reason: receipt.Reason}, ctx.Err()
}
