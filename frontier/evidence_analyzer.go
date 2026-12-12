package frontier

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
	"sort"
	"time"
)

// EvidenceAnalyzer runs the existing detector policy on a resource-owned
// transaction. It never starts workers, schedules URLs or acknowledges input.
// Keeping one implementation avoids separate Badger/Pebble/SQLite detectors.
type EvidenceAnalyzer struct {
	Repeated  repetition.Settings
	Epoch     string
	Clock     func() time.Time
	Traps     *trap.Settings
	TrapClock func() time.Time
}

// NewEvidenceAnalyzer prepares the same pure detector settings and compatibility
// epoch without opening a storage engine. Resource owners supply transactions.
func NewEvidenceAnalyzer(p StoreParams) (EvidenceAnalyzer, error) {
	settings := repetition.Default()
	settings.Mode = "off"
	if p.RepeatedPages != nil {
		settings = *p.RepeatedPages
	}
	if err := settings.Validate(); err != nil {
		return EvidenceAnalyzer{}, err
	}
	var traps *trap.Settings
	if p.Traps != nil {
		copy := *p.Traps
		if err := copy.Validate(); err != nil {
			return EvidenceAnalyzer{}, err
		}
		traps = &copy
	}
	return EvidenceAnalyzer{Repeated: settings, Epoch: repeatedSettingsEpoch(settings), Traps: traps}, nil
}
func repeatedSettingsEpoch(settings repetition.Settings) string {
	return repetition.SettingsEpoch(settings)
}

func (s *Store) evidenceAnalyzer() EvidenceAnalyzer {
	return EvidenceAnalyzer{Repeated: s.repeatedSettings(), Epoch: s.repeatedEpoch, Traps: s.params.Traps, TrapClock: s.clockNow}
}
func (s EvidenceAnalyzer) now() time.Time {
	if s.Clock != nil {
		return s.Clock()
	}
	return time.Now()
}
func (s EvidenceAnalyzer) trapNow() time.Time {
	if s.TrapClock != nil {
		return s.TrapClock()
	}
	return s.now()
}

func (s EvidenceAnalyzer) MatchRepeated(tx EvidenceTransaction, p repetition.Profile) (string, error) {
	settings := s.Repeated
	ids, err := tx.StructureCandidates("repeated/band/", p.Structure)
	if err != nil {
		return "", err
	}
	bucketID := ""
	best := float64(-1)
	var bucket repeatedBucket
	for id := range ids {
		var b repeatedBucket
		if err := tx.Read("repeated/bucket/"+id, &b); err != nil {
			return "", err
		}
		score := trap.Similarity(b.Signature, p.Structure)
		if score >= settings.StructureSimilarity && (score > best || score == best && id < bucketID) {
			best = score
			bucketID = id
			bucket = b
		}
	}
	if bucketID == "" {
		tx.InvalidateStructure("repeated/band/")
		bucketID = repeatedDigest(p.Structure)
		bucket.Signature = p.Structure
		if err := tx.IndexStructure("repeated/band/", bucketID, p.Structure); err != nil {
			return "", err
		}
	}
	familyID := ""
	best = -1.
	var family repeatedFamily
	winnerKey, winnerComplete := "", false
	for at := len(bucket.Families) - 1; at >= 0 && at >= len(bucket.Families)-settings.FamilyWindow; at-- {
		f, complete, err := tx.ReadRepeatedCandidate(bucket.Families[at], len(bucket.Families) == 1)
		if err == ErrEvidenceMissing {
			continue
		} else if err != nil {
			return "", err
		}
		m := repetition.Compare(p, f.Prototype)
		score := m.Structure + m.Text + m.Destinations
		if m.Qualifies(settings) && (score > best || score == best && f.ID < familyID) {
			familyID = f.ID
			family = f
			winnerKey, winnerComplete = "repeated/family/"+bucket.Families[at], complete
			family.Measurements = m
			best = score
		}
	}
	if winnerKey != "" && !winnerComplete {
		measurements := family.Measurements
		if err := tx.Read(winnerKey, &family); err != nil {
			return "", err
		}
		family.Measurements = measurements
	}
	if familyID == "" {
		familyID = repeatedDigest(struct {
			Structure, Text trap.HashVector
			Destinations    repetition.DestinationVector
		}{p.Structure, p.Text, p.Destinations})
		if err := optionalEvidenceRead(tx, "repeated/family/"+familyID, &family); err != nil {
			return "", err
		}
		family.ID = familyID
		family.Representative = p.URI
		family.Prototype = p
		family.Measurements = repetition.Measurement{Structure: 1, Text: 1, Destinations: 1}
	}
	family.Bucket = bucketID
	was := family.Epoch == s.Epoch && family.Confirmed && !family.Exempt
	family = repetition.ObserveFamily(family, p, s.Epoch, settings)
	if was != (family.Confirmed && !family.Exempt) {
		if err := tx.MarkRouting(); err != nil {
			return "", err
		}
	}
	if err := tx.Write("repeated/family/"+familyID, family); err != nil {
		return "", err
	}
	kept := bucket.Families[:0]
	for _, id := range bucket.Families {
		if id != familyID {
			kept = append(kept, id)
		}
	}
	bucket.Families = append(kept, familyID)
	if len(bucket.Families) > settings.FamilyWindow {
		bucket.Families = bucket.Families[len(bucket.Families)-settings.FamilyWindow:]
	}
	return familyID, tx.Write("repeated/bucket/"+bucketID, bucket)
}

func (s EvidenceAnalyzer) ObserveRepeated(tx EvidenceTransaction, p repetition.Profile, reason string, live bool, epoch int64) error {
	settings := s.Repeated
	key := "repeated/page/" + repeatedPageKey(p.URI)
	var page repeatedPage
	if err := optionalEvidenceRead(tx, key, &page); err != nil {
		return err
	}
	if page.Epoch == s.Epoch && page.Event != "" && page.Event == p.Event {
		return nil
	}
	// An older successful origin response may fill missing evidence after a
	// newer failure/forward. It must not replace the newer delivery's routing.
	evidenceOnly := !live && reason == "" && page.Epoch == s.Epoch && page.Reason != "" &&
		(page.Timestamp > p.Timestamp || page.Timestamp == p.Timestamp && page.QueuedAt > p.QueuedAt)
	if page.Epoch == s.Epoch && (page.Timestamp > p.Timestamp || page.Timestamp == p.Timestamp && page.QueuedAt > p.QueuedAt) && !evidenceOnly {
		return nil
	}
	if page.Epoch == s.Epoch && !live && epoch > 0 && page.LastLive >= epoch && !evidenceOnly {
		return nil
	}
	var host repeatedSite
	if err := optionalEvidenceRead(tx, "repeated/site/"+p.Site, &host); err != nil {
		return err
	}
	for _, o := range host.Window {
		if host.Epoch == s.Epoch && o.Event == p.Event {
			return nil
		}
	}
	// Old replay outside the retained window cannot displace newer evidence.
	if host.Epoch == s.Epoch && len(host.Window) >= settings.SiteWindow {
		old := host.Window[0]
		if p.Timestamp < old.Timestamp || p.Timestamp == old.Timestamp && p.QueuedAt < old.QueuedAt {
			return nil
		}
	}
	field := "eligible"
	if reason != "" {
		field = reason
	}
	if err := tx.Increment("repeated/coverage/"+field, 1); err != nil {
		return err
	}
	familyID := ""
	var err error
	if reason == "" {
		familyID, err = s.MatchRepeated(tx, p)
		if err != nil {
			return err
		}
	}
	counts := func(window []repeatedObservation) map[string]int {
		v := map[string]int{}
		for _, o := range window {
			if o.Family != "" {
				v[o.Family]++
			}
		}
		return v
	}
	sameHostEpoch := host.Epoch == s.Epoch
	if !sameHostEpoch {
		host.Window = nil
	}
	oldCounts := counts(host.Window)
	oldWindow := append([]repeatedObservation{}, host.Window...)
	oldActive, err := s.RepeatedFamilyActive(tx, page.Family)
	if err != nil {
		return err
	}
	// Failed deliveries contain no new content. Unknown successful content
	// still occupies the bounded observation window, as before; it must not
	// preserve an old family indefinitely when a site's material changes.
	if reason != "unsuccessful" && reason != "invalid_uri" && reason != "invalid_effective_uri" {
		host.Window = append(host.Window, repeatedObservation{URI: p.URI, Reason: reason, Event: p.Event, Family: familyID, Timestamp: p.Timestamp, QueuedAt: p.QueuedAt, Eligible: reason == ""})
	}
	sort.SliceStable(host.Window, func(i, j int) bool {
		a, b := host.Window[i], host.Window[j]
		if a.Timestamp != b.Timestamp {
			return a.Timestamp < b.Timestamp
		}
		if a.QueuedAt != b.QueuedAt {
			return a.QueuedAt < b.QueuedAt
		}
		return a.Event < b.Event
	})
	if len(host.Window) > settings.SiteWindow {
		host.Window = host.Window[len(host.Window)-settings.SiteWindow:]
	}
	newCounts := counts(host.Window)
	changed := map[string]bool{}
	for id := range oldCounts {
		changed[id] = true
	}
	for id := range newCounts {
		changed[id] = true
	}
	delta := repetition.Update{}
	priorityChanged := false
	for id := range changed {
		var f repeatedFamily
		if err := tx.Read("repeated/family/"+id, &f); err == ErrEvidenceMissing {
			continue
		} else if err != nil {
			return err
		}
		was := f.Epoch == s.Epoch && f.Confirmed && !f.Exempt
		// Cleanup can remove a family and its membership index while retaining
		// unrelated sites' windows. A recreated family must count those sites
		// from its current durable memberships, not from stale window labels.
		member := "repeated/member/" + id + "/" + p.Site
		hadMember := false
		if err := tx.Exists([]byte(member)); err == nil {
			hadMember = sameHostEpoch
		} else if err != ErrEvidenceMissing {
			return err
		}
		if !hadMember && newCounts[id] > 0 {
			f.Sites++
		}
		if hadMember && newCounts[id] == 0 {
			f.Sites--
		}
		allowed := map[string]bool{}
		for _, o := range host.Window {
			if o.Family == id {
				allowed[o.Event] = true
			}
		}
		kept := f.Evidence[:0]
		for _, e := range f.Evidence {
			if e.Site != p.Site || allowed[e.Event] {
				kept = append(kept, e)
			}
		}
		f.Evidence = kept
		retainRepeatedEvidence(&f, settings)
		priorityChanged = priorityChanged || (was != (f.Confirmed && !f.Exempt))
		delta.Families = append(delta.Families, f.Family)
		if newCounts[id] > 0 {
			if err := tx.Write(member, newCounts[id]); err != nil {
				return err
			}
		} else if err := tx.Delete([]byte(member)); err != nil {
			return err
		}
		if f.Sites == 0 && !f.Exempt {
			if err := s.RemoveRepeatedPrototype(tx, f); err != nil {
				return err
			}
		} else if err := tx.Write("repeated/family/"+id, f); err != nil {
			return err
		}
	}
	host.Site = p.Site
	host.URI = p.URI
	host.Epoch = s.Epoch
	host.Samples = len(host.Window)
	host.Eligible = 0
	host.Reason = reason
	for _, o := range host.Window {
		if o.Eligible {
			host.Eligible++
		}
	}
	host.Family = ""
	host.Dominance = 0
	for id, n := range newCounts {
		ratio := float64(n) / float64(max(1, host.Eligible))
		if ratio >= settings.HostDominance && (ratio > host.Dominance || ratio == host.Dominance && id < host.Family) {
			host.Family = id
			host.Dominance = ratio
		}
	}
	if live {
		host.LastLive = s.now().UnixNano()
	}
	if err := tx.Write("repeated/site/"+p.Site, host); err != nil {
		return err
	}
	if writer, ok := tx.(HostRoutingWriter); ok {
		if err := writer.StageRepeatedHostRouting(p.Site, BuildHostRouting(host.Window, p.Site, host.Epoch, settings)); err != nil {
			return err
		}
	}

	if page.ID == 0 {
		var err error
		page.ID, err = tx.AllocateSourceID(p.URI, p.Site)
		if err != nil {
			return err
		}
	}
	current := repeatedPage{ID: page.ID, URI: p.URI, Site: p.Site, Family: familyID, Event: p.Event, Timestamp: p.Timestamp, QueuedAt: p.QueuedAt, Epoch: s.Epoch, Reason: reason}
	if live {
		current.LastLive = s.now().UnixNano()
	}
	if evidenceOnly {
		current = page
	}
	if err := tx.Write(key, current); err != nil {
		return err
	}
	if err := tx.Write(fmt.Sprintf("repeated/source/%020d", page.ID), current); err != nil {
		return err
	}
	active, err := s.RepeatedFamilyActive(tx, familyID)
	if err != nil {
		return err
	}
	affected := map[string]string{repeatedHostname(p.URI): p.URI}
	retained := map[string]bool{}
	for _, o := range host.Window {
		retained[o.Event] = true
	}
	for _, o := range oldWindow {
		if !retained[o.Event] {
			affected[repeatedHostname(o.URI)] = o.URI
		}
	}
	membershipChanged := false
	for name, uri := range affected {
		if name == "" {
			continue
		}
		before := repeatedHostMembership(oldWindow, uri, p.Site, s.Epoch, settings)
		after := repeatedHostMembership(host.Window, uri, p.Site, s.Epoch, settings)
		was, err := s.RepeatedFamilyActive(tx, before.Family)
		if err != nil {
			return err
		}
		now, err := s.RepeatedFamilyActive(tx, after.Family)
		if err != nil {
			return err
		}
		membershipChanged = membershipChanged || before.Family != after.Family && (was || now)
		delta.Hosts = append(delta.Hosts, after)
	}
	if membershipChanged || priorityChanged || page.Event != "" && (oldActive != active || page.Family != familyID && (oldActive || active)) || !live && active {
		if err := tx.MarkRouting(); err != nil {
			return err
		}
	}

	return tx.Project(delta)
}

func (s EvidenceAnalyzer) RepeatedFamilyActive(tx EvidenceTransaction, id string) (bool, error) {
	if id == "" {
		return false, nil
	}
	if projected, ok := tx.(interface {
		ReadRepeatedFamilyEligibility(string, string, int) (bool, error)
	}); ok {
		active, err := projected.ReadRepeatedFamilyEligibility(id, s.Epoch, s.Repeated.MinimumSites)
		if err == ErrEvidenceMissing {
			return false, nil
		}
		return active, err
	}
	epoch, supportSites, exempt, err := tx.ReadRepeatedFamilyStatus(id)
	if err == ErrEvidenceMissing {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return epoch == s.Epoch && supportSites >= s.Repeated.MinimumSites && !exempt, nil
}

func (s EvidenceAnalyzer) RemoveRepeatedPrototype(tx EvidenceTransaction, f repeatedFamily) error {
	if err := tx.Delete([]byte("repeated/family/" + f.ID)); err != nil {
		return err
	}
	if f.Bucket == "" {
		return nil
	}
	var bucket repeatedBucket
	if err := optionalEvidenceRead(tx, "repeated/bucket/"+f.Bucket, &bucket); err != nil {
		return err
	}
	ids := bucket.Families[:0]
	for _, id := range bucket.Families {
		if id != f.ID {
			ids = append(ids, id)
		}
	}
	bucket.Families = ids
	if len(ids) > 0 {
		return tx.Write("repeated/bucket/"+f.Bucket, bucket)
	}
	for band := 0; band < 16 && len(bucket.Signature) == 64; band++ {
		key := fmt.Sprintf("repeated/band/%02d/%016x%016x%016x%016x/%s", band, bucket.Signature[band*4], bucket.Signature[band*4+1], bucket.Signature[band*4+2], bucket.Signature[band*4+3], f.Bucket)
		if err := tx.Delete([]byte(key)); err != nil {
			return err
		}
	}
	return tx.Delete([]byte("repeated/bucket/" + f.Bucket))
}

func (s EvidenceAnalyzer) RecordRepeatedForward(tx EvidenceTransaction, p repetition.Profile, live bool, epoch int64) error {
	if p.RequestedURI == "" || p.RequestedURI == p.URI {
		return nil
	}
	key := "repeated/page/" + repeatedPageKey(p.RequestedURI)
	var old repeatedPage
	if err := optionalEvidenceRead(tx, key, &old); err != nil {
		return err
	}
	if old.Epoch == s.Epoch {
		if !live && epoch > 0 && old.LastLive >= epoch {
			return nil
		}
		if old.Event == p.Event || old.Timestamp > p.Timestamp || old.Timestamp == p.Timestamp && old.QueuedAt > p.QueuedAt {
			return nil
		}
	}
	if old.ID == 0 {
		var err error
		old.ID, err = tx.AllocateSourceID(p.RequestedURI, site.Key(p.RequestedURI))
		if err != nil {
			return err
		}
	}
	next := repeatedPage{ID: old.ID, URI: p.RequestedURI, Site: site.Key(p.RequestedURI), Event: p.Event, Timestamp: p.Timestamp, QueuedAt: p.QueuedAt, Epoch: s.Epoch, Reason: "forwarded"}
	// Scheme/path redirects on the same exact host retain ownership. A
	// different hostname (including a sibling subdomain) cannot borrow it.
	if repeatedHostname(p.RequestedURI) == repeatedHostname(p.URI) {
		var target repeatedPage
		if err := optionalEvidenceRead(tx, "repeated/page/"+repeatedPageKey(p.URI), &target); err != nil {
			return err
		}
		if target.Epoch == s.Epoch && target.Event == p.Event {
			next.Family = target.Family
		}
	}
	if live {
		next.LastLive = s.now().UnixNano()
	}
	if err := tx.Write(key, next); err != nil {
		return err
	}
	if err := tx.Write(fmt.Sprintf("repeated/source/%020d", next.ID), next); err != nil {
		return err
	}
	if err := tx.Increment("repeated/coverage/forwarded", 1); err != nil {
		return err
	}
	if old.Family != next.Family {
		return tx.MarkRouting()
	}
	return nil
}

func (s EvidenceAnalyzer) ClosestTrapFamily(tx EvidenceTransaction, candidates map[string]bool, signature []uint64, minimum float64) (TrapFamily, float64, error) {
	return s.closestTrapFamily(tx, candidates, signature, minimum, true)
}
func (s EvidenceAnalyzer) closestTrapFamily(tx EvidenceTransaction, candidates map[string]bool, signature []uint64, minimum float64, full bool) (TrapFamily, float64, error) {
	var family TrapFamily
	best, bestKey, bestStoredID := float64(0), "", ""
	single := len(candidates) == 1
	for id := range candidates {
		var header trapFamilyHeader
		if single && full {
			if err := tx.Read("trap/family/"+id, &family); err != nil {
				return TrapFamily{}, 0, err
			}
			header.ID, header.Signature = family.ID, family.Signature
		} else {
			var err error
			header.ID, header.Signature, err = tx.ReadTrapHeader("trap/family/" + id)
			if err != nil {
				return TrapFamily{}, 0, err
			}
		}
		score := trap.Similarity(signature, header.Signature)
		if score >= minimum && (score > best || score == best && id < bestStoredID) {
			best, bestKey, bestStoredID = score, id, header.ID
			if !full {
				family = TrapFamily{ID: header.ID, Signature: header.Signature}
			}
		}
	}
	if bestKey == "" {
		return TrapFamily{}, best, nil
	}
	if !single && full {
		if err := tx.Read("trap/family/"+bestKey, &family); err != nil {
			return TrapFamily{}, 0, err
		}
	}
	return family, best, nil
}

func (s EvidenceAnalyzer) PrepareTrap(tx EvidenceTransaction, o trap.Observation, blocked, changed *bool) error {
	p := s.Traps
	if p == nil || !p.Enabled || len(o.Signature) != 64 || o.Tokens < 5 {
		return nil
	}
	if e := tx.Exists([]byte("trap/allow/" + o.Site)); e == nil {
		return nil
	}
	if e := tx.Exists([]byte("trap/blocked/" + o.Site)); e == nil {
		*blocked = true
		return nil
	} else if e != ErrEvidenceMissing {
		return e
	}
	candidates, err := tx.StructureCandidates("trap/band/", o.Signature)
	if err != nil {
		return err
	}
	preparer, fast := tx.(TrapUpdatePreparer)
	family, similarity, err := s.closestTrapFamily(tx, candidates, o.Signature, p.Similarity, !fast)
	if err != nil {
		return err
	}
	if family.ID == "" {
		// Sparse pages cannot seed a link-network suspicion. Once a family is
		// under observation, sparse pages still reset its consecutive evidence.
		if o.Links < p.MinimumLinks {
			return nil
		}
		raw, _ := json.Marshal(o.Signature)
		digest := sha256.Sum256(raw)
		family = TrapFamily{ID: fmt.Sprintf("%x", digest[:12]), Signature: o.Signature}
		tx.InvalidateStructure("trap/band/")
		similarity = 1
		for band := 0; band < 16; band++ {
			key := fmt.Sprintf("trap/band/%02d/%016x%016x%016x%016x/%s", band, o.Signature[band*4], o.Signature[band*4+1], o.Signature[band*4+2], o.Signature[band*4+3], family.ID)
			if e := tx.Write(key, true); e != nil {
				return e
			}
		}
	}
	var update PreparedTrapUpdate
	if fast {
		update, err = preparer.PrepareTrapUpdate(family, o, *p)
		if err != nil {
			return err
		}
	} else {
		advance := trap.AdvanceFamily(family, o, p)
		family = advance.Family
		update = PreparedTrapUpdate{FreshLinks: advance.FreshLinks, Redundancy: advance.Redundancy, Novelty: advance.Novelty, Qualified: advance.Qualified, Eligible: advance.Eligible, Stage: func() error { return tx.WriteTrapFamily("trap/family/"+family.ID, family) }}
	}
	if update.Stage == nil {
		return fmt.Errorf("trap preparation did not provide staged effects")
	}
	freshLinks, redundancy, novelty := update.FreshLinks, update.Redundancy, update.Novelty
	qualified, eligibleSites := update.Qualified, update.Eligible
	if len(eligibleSites) >= 3 && p.Automatic {
		for key := range eligibleSites {
			if e := tx.Exists([]byte("trap/allow/" + key)); e == nil {
				continue
			}
			decision := TrapDecision{CrossSiteLinks: o.CrossSiteLinks, FreshLinks: freshLinks, Site: key, Family: family.ID, At: s.trapNow().UTC(), Samples: qualified[key], Sites: len(eligibleSites), Similarity: similarity, Redundancy: redundancy, Novelty: novelty, Reason: "repeated_structure_and_discovery_with_low_novelty", Settings: *p}
			if e := tx.Write("trap/blocked/"+key, decision); e != nil {
				return e
			}
			if key == o.Site {
				*blocked = true
			}
		}
	}
	*changed = true
	return update.Stage()
}

// EvidenceConfiguration returns detector parameters, not storage ownership or
// worker controls. Resource adapters use the same epoch and policy algorithms.
func (s *Store) EvidenceConfiguration() EvidenceAnalyzer {
	a := s.evidenceAnalyzer()
	if a.Traps != nil {
		settings := *a.Traps
		a.Traps = &settings
	}
	return a
}
