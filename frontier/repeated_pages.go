package frontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/message"
)

type repeatedBucket struct {
	Signature trap.HashVector `json:"signature"`
	Families  []string        `json:"families"`
}
type repeatedFamily = repetition.FamilyState
type repeatedEvidence = repetition.Evidence
type repeatedObservation = repetition.Observation
type repeatedSite = repetition.SiteState
type repeatedPage = repetition.PageState

func repeatedDigest(v interface{}) string {
	b, _ := json.Marshal(v)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}
func repeatedPageKey(uri string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(uri))) }
func repeatedRead(tx *badger.Txn, k string, v interface{}) error {
	e := read(tx, k, v)
	if e == badger.ErrKeyNotFound {
		return nil
	}
	return e
}
func (s *Store) repeatedSettings() repetition.Settings {
	if s.params.RepeatedPages == nil {
		p := repetition.Default()
		p.Mode = "off"
		return p
	}
	return *s.params.RepeatedPages
}

// OutcomeAnalysis adds profile updates to the existing durable outcome commit.
// Ineligible pages therefore do not introduce another per-response transaction.
func (s *Store) OutcomeAnalysis(ctx context.Context, id string, c message.CompositeAnalysis, links []string) error {
	p := s.repeatedSettings()
	if p.Mode == "off" {
		return s.Outcome(c.FetcherResponse)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	profile, reason := repetition.Build(c, links, p)
	if profile.Event == "" {
		profile.Event = id
	}
	uris := []string{c.URI}
	if c.EffectiveURI != "" {
		uris = append(uris, c.EffectiveURI)
	}
	return s.policy.GuardMany(uris, func() error {
		return s.outcome(c.FetcherResponse, func(tx *badger.Txn) error {
			if err := s.observeRepeated(tx, profile, reason, true, 0); err != nil {
				return err
			}
			return s.recordRepeatedForward(tx, profile, true, 0)
		})
	})
}

// AnalyzeRepeated is also used by the resumable stored-results operation. Its
// epoch prevents old files from replacing observations made live during a job.
func (s *Store) AnalyzeRepeated(ctx context.Context, id string, c message.CompositeAnalysis, links []string, epoch int64) error {
	prepared, err := s.PrepareRepeatedAnalysis(ctx, id, c, links)
	if err != nil {
		return err
	}
	return s.AnalyzeRepeatedBatch(ctx, []RepeatedAnalysis{prepared}, epoch)
}

// RepeatedAnalysis retains compact prepared evidence, never response bodies.
// Values belong to the store that prepared them.
type RepeatedAnalysis struct {
	owner   *Store
	profile repetition.Profile
	reason  string
	uris    []string
}

func (s *Store) PrepareRepeatedAnalysis(ctx context.Context, id string, c message.CompositeAnalysis, links []string) (RepeatedAnalysis, error) {
	if err := ctx.Err(); err != nil {
		return RepeatedAnalysis{}, err
	}
	p := s.repeatedSettings()
	if p.Mode == "off" {
		return RepeatedAnalysis{}, fmt.Errorf("repeated-page analysis is off")
	}
	profile, reason := repetition.Build(c, links, p)
	if profile.Event == "" {
		profile.Event = id
	}
	uris := []string{c.URI}
	if c.EffectiveURI != "" {
		uris = append(uris, c.EffectiveURI)
	}
	return RepeatedAnalysis{s, profile, reason, uris}, nil
}

// AnalyzeRepeatedBatch commits an existing bounded reader pass together. The
// caller checkpoints only after this returns. Failed/partial split commits can
// be replayed through the same delivery identities.
func (s *Store) AnalyzeRepeatedBatch(ctx context.Context, batch []RepeatedAnalysis, epoch int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(batch) > 128 {
		return fmt.Errorf("repeated-page analysis batch exceeds 128 records")
	}
	if len(batch) == 0 {
		return nil
	}
	uris := make([]string, 0, len(batch)*2)
	for _, item := range batch {
		if item.owner != s {
			return fmt.Errorf("repeated-page analysis belongs to another store")
		}
		uris = append(uris, item.uris...)
	}
	err := s.policy.GuardMany(uris, func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.update(func(tx *badger.Txn) error {
			for _, item := range batch {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := s.observeRepeated(tx, item.profile, item.reason, epoch == 0, epoch); err != nil {
					return err
				}
				if err := s.recordRepeatedForward(tx, item.profile, epoch == 0, epoch); err != nil {
					return err
				}
			}
			return nil
		})
	})
	if errors.Is(err, badger.ErrTxnTooBig) && len(batch) > 1 {
		middle := len(batch) / 2
		if err = s.AnalyzeRepeatedBatch(ctx, batch[:middle], epoch); err != nil {
			return err
		}
		return s.AnalyzeRepeatedBatch(ctx, batch[middle:], epoch)
	}
	return err
}

func (s *Store) matchRepeated(tx *badger.Txn, p repetition.Profile, caches ...*structureLookupCache) (string, error) {
	return s.evidenceAnalyzer().MatchRepeated(s.detectorTransaction(tx, caches...), p)
}

func (s *Store) observeRepeated(tx *badger.Txn, p repetition.Profile, reason string, live bool, epoch int64, caches ...*structureLookupCache) error {
	return s.evidenceAnalyzer().ObserveRepeated(s.detectorTransaction(tx, caches...), p, reason, live, epoch)
}

func (s *Store) repeatedFamilyActive(tx *badger.Txn, id string) (bool, error) {
	return s.evidenceAnalyzer().RepeatedFamilyActive(s.detectorTransaction(tx), id)
}

// A classifier lives for one bounded database transaction. Repeated provenance
// checks share decoded evidence; no raw bodies or cross-delivery caches persist.
type EvidenceClassifier struct {
	analyzer   EvidenceAnalyzer
	shared     *repeatedReadCache
	tx         EvidenceTransaction
	sources    map[int64]bool
	references map[string]int64
	hosts      map[string]repeatedSite
	families   map[string]bool
	rawHosts   map[string]repetition.Host
}

type repeatedClassifier = EvidenceClassifier

func newRepeatedClassifier(s *Store, tx *badger.Txn) *repeatedClassifier {
	return s.evidenceAnalyzer().NewClassifier(s.detectorTransaction(tx))
}

func (s EvidenceAnalyzer) NewClassifier(tx EvidenceTransaction) *EvidenceClassifier {
	return &EvidenceClassifier{analyzer: s, tx: tx, sources: map[int64]bool{}, references: map[string]int64{}, hosts: map[string]repeatedSite{}, families: map[string]bool{}, rawHosts: map[string]repetition.Host{}}
}

func (c *repeatedClassifier) reference(uri string) (int64, error) {
	if id, known := c.references[uri]; known {
		return id, nil
	}
	if c.shared != nil {
		if id, known := c.shared.references[uri]; known {
			c.references[uri] = id
			return id, nil
		}
	}
	var p repeatedPage
	if err := optionalEvidenceRead(c.tx, "repeated/page/"+repeatedPageKey(uri), &p); err != nil {
		return 0, err
	}
	c.rememberReference(uri, p.ID)
	return p.ID, nil
}
func (c *repeatedClassifier) source(id int64) (bool, error) {
	if id == 0 {
		return false, nil
	}
	if value, ok := c.sources[id]; ok {
		return value, nil
	}
	if c.shared != nil {
		if value, ok := c.shared.sources[id]; ok {
			c.sources[id] = value
			return value, nil
		}
	}
	var p repeatedPage
	if err := optionalEvidenceRead(c.tx, fmt.Sprintf("repeated/source/%020d", id), &p); err != nil {
		return false, err
	}
	if p.Epoch != c.analyzer.Epoch {
		c.rememberSource(id, false)
		return false, nil
	}

	name := repeatedHostname(p.URI)
	raw, known := c.rawHosts[name]
	if !known {
		available := false
		if reader, ok := c.tx.(HostRoutingReader); ok {
			family, epoch, ready, err := reader.ReadRepeatedHostRouting(p.Site, name)
			if err != nil {
				return false, err
			}
			if ready {
				raw = repetition.Host{Host: name, Site: p.Site, Family: family, Epoch: epoch}
				available = true
			}
		}
		if !available {
			h, seen := c.hosts[p.Site]
			if !seen {
				if err := optionalEvidenceRead(c.tx, "repeated/site/"+p.Site, &h); err != nil {
					return false, err
				}
				c.hosts[p.Site] = h
			}
			raw = repeatedHostMembership(h.Window, p.URI, p.Site, h.Epoch, c.analyzer.Repeated)
		}
		c.rawHosts[name] = raw
	}

	if raw.Epoch != c.analyzer.Epoch || raw.Family != p.Family {
		c.rememberSource(id, false)
		return false, nil
	}
	active, known := c.families[p.Family]
	if !known && c.shared != nil {
		active, known = c.shared.families[p.Family]
	}
	if !known {
		var err error
		active, err = c.analyzer.RepeatedFamilyActive(c.tx, p.Family)
		if err != nil {
			return false, err
		}
		c.rememberFamily(p.Family, active)
	}
	c.rememberSource(id, active)
	return active, nil
}
func (s *Store) candidateRepeated(tx *badger.Txn, c Candidate, caches ...*repeatedClassifier) (bool, error) {
	var lookup *repeatedClassifier
	if len(caches) > 0 {
		lookup = caches[0]
	} else {
		lookup = newRepeatedClassifier(s, tx)
	}
	return lookup.IsRepeated(c)
}

// These operations retain the existing bounded provenance rules; the resource
// supplies a read transaction and owns commit-time generation checks.
func (lookup *EvidenceClassifier) IsRepeated(c Candidate) (bool, error) {
	if lookup.analyzer.Repeated.Mode != "deprioritize" || c.NormalPinned {
		return false, nil
	}

	origins := c.Origins
	if len(origins) == 0 {
		if c.Request.Origin == "" {
			return false, nil
		}
		id, err := lookup.reference(c.Request.Origin)
		if err != nil {
			return false, err
		}
		origins = []int64{id}
	}
	for _, id := range origins {
		ok, err := lookup.source(id)
		if err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}
func (s *Store) mergeRepeatedOrigins(c *Candidate, origin string, cache *repeatedClassifier) error {
	return cache.MergeOrigins(c, origin)
}
func (lookup *EvidenceClassifier) MergeOrigins(c *Candidate, origin string) error {
	pinned, sources, err := repetition.MergeSources(c.Request.Origin, c.NormalPinned, c.Origins, origin, lookup.reference)
	if err == nil {
		c.NormalPinned, c.Origins = pinned, sources
	}
	return err
}

func (s *Store) enqueueRepeatedProjection(tx *badger.Txn, delta repetition.Update) error {
	var revision int64
	if err := repeatedRead(tx, "repeated/revision", &revision); err != nil {
		return err
	}
	revision++
	delta.Revision = revision
	delta.Epoch = s.repeatedEpoch
	if s.repeatedSettings().Mode == "off" {
		delta.Epoch = ""
	}
	if err := write(tx, "repeated/revision", revision); err != nil {
		return err
	}
	return write(tx, fmt.Sprintf("repeated/projection/%020d", revision), delta)
}

// DrainRepeatedProjection is for quiescent lifecycle boundaries. Live publishers
// retain one bounded FlushRepeated pass; pause/shutdown finish the captured
// revision before releasing the report, without acknowledging uncommitted writes.
func (s *Store) DrainRepeatedProjection(ctx context.Context, w repetition.Writer) error {
	if w == nil {
		return nil
	}
	var target int64
	if err := s.view(func(tx *badger.Txn) error { return repeatedRead(tx, "repeated/revision", &target) }); err != nil {
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var projected int64
		if err := s.view(func(tx *badger.Txn) error { return repeatedRead(tx, "repeated/projected", &projected) }); err != nil {
			return err
		}
		if projected >= target {
			return nil
		}
		if err := s.FlushRepeated(ctx, w); err != nil {
			return err
		}
	}
}

func (s *Store) FlushRepeated(ctx context.Context, w repetition.Writer) error {
	return s.flushRepeated(ctx, w, nil)
}

// Optional native diagnostics preserve the existing resource/worker contract.
func (s *Store) FlushRepeatedMeasured(ctx context.Context, w repetition.Writer, observe func(string, time.Duration)) error {
	return s.flushRepeated(ctx, w, observe)
}
func (s *Store) flushRepeated(ctx context.Context, w repetition.Writer, observe func(string, time.Duration)) error {
	measure := func(name string, started time.Time) {
		if observe != nil {
			observe(name, time.Since(started))
		}
	}
	if w == nil {
		return nil
	}
	updates := []repetition.Update{}
	keys := []string{}
	var through int64
	epoch := s.repeatedEpoch
	if s.repeatedSettings().Mode == "off" {
		epoch = ""
	}
	readStarted := time.Now()
	var decoded time.Duration
	readErr := s.boundedReadView(func(tx *badger.Txn) error {
		decodeStarted := time.Now()
		defer func() { decoded = time.Since(decodeStarted) }()
		var revision, projected int64
		if err := repeatedRead(tx, "repeated/revision", &revision); err != nil {
			return err
		}
		if err := repeatedRead(tx, "repeated/projected", &projected); err != nil {
			return err
		}
		if projected >= revision {
			return nil
		}
		// Sequence keys avoid repeatedly seeking through deleted outbox entries.
		// Protection may remove entries; gaps still consume bounded progress.
		through = min(revision, projected+128)
		for next := projected + 1; next <= through; next++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			k := fmt.Sprintf("repeated/projection/%020d", next)
			var u repetition.Update
			if err := read(tx, k, &u); err == badger.ErrKeyNotFound {
				continue
			} else if err != nil {
				return err
			}
			updates = append(updates, u)
			keys = append(keys, k)
		}
		return nil
	})
	readElapsed := time.Since(readStarted)
	if observe != nil {
		observe("publisher_projection_decode", decoded)
		observe("publisher_projection_read", readElapsed)
	}
	if readErr != nil {
		return readErr
	}
	if through > 0 && (len(updates) == 0 || updates[len(updates)-1].Revision < through) {
		// Keep report-side completion barriers in step even when protection
		// removed the final records in this range. This carries no page data.
		updates = append(updates, repetition.Update{Revision: through, Epoch: epoch})
	}
	if len(updates) > 0 {
		reportStarted := time.Now()
		reportErr := w.RepeatedPages(updates)
		measure("publisher_projection_report", reportStarted)
		if reportErr != nil {
			return reportErr
		}
	}
	if through == 0 {
		return nil
	}
	waitStarted := time.Now()
	s.mu.Lock()
	waited := time.Since(waitStarted)
	commitStarted := time.Now()
	commitErr := func() error {
		defer s.mu.Unlock()
		return s.update(func(tx *badger.Txn) error {
			for _, k := range keys {
				if err := tx.Delete([]byte(k)); err != nil {
					return err
				}
			}
			var projected int64
			if err := repeatedRead(tx, "repeated/projected", &projected); err != nil {
				return err
			}
			if through > projected {
				return write(tx, "repeated/projected", through)
			}
			return nil
		})
	}()
	committed := time.Since(commitStarted)
	if observe != nil {
		observe("publisher_projection_checkpoint_wait", waited)
		observe("publisher_projection_checkpoint_commit", committed)
	}
	return commitErr
}

type RepeatedView struct {
	Mode           string              `json:"mode"`
	DowngradeReady bool                `json:"downgrade_ready"`
	Revision       int64               `json:"revision"`
	Families       []repetition.Family `json:"families"`
	Hosts          []repetition.Host   `json:"hosts"`
	Coverage       map[string]int64    `json:"coverage"`
	After          string              `json:"after,omitempty"`
	Routing        RepeatedRouting     `json:"routing"`
}

func (s *Store) RepeatedPages(ctx context.Context, query, after string, limit int) (RepeatedView, error) {
	if len(query) > 253 || len(after) > 260 {
		return RepeatedView{}, fmt.Errorf("family query or cursor too long")
	}
	if limit < 1 || limit > 100 {
		limit = 50
	}
	v := RepeatedView{Mode: s.repeatedSettings().Mode, Families: []repetition.Family{}, Hosts: []repetition.Host{}, Coverage: map[string]int64{}}
	query = strings.ToLower(strings.TrimSpace(query))
	err := s.view(func(tx *badger.Txn) error {
		if err := repeatedRead(tx, "repeated/revision", &v.Revision); err != nil {
			return err
		}
		if err := repeatedRead(tx, "repeated/routing", &v.Routing); err != nil {
			return err
		}
		v.DowngradeReady = v.Mode == "off" && v.Routing.Phase == ""
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		for it.Seek([]byte("repeated/coverage/")); it.ValidForPrefix([]byte("repeated/coverage/")); it.Next() {
			var n int64
			k := string(it.Item().Key())
			if err := read(tx, k, &n); err != nil {
				return err
			}
			v.Coverage[strings.TrimPrefix(k, "repeated/coverage/")] = n
		}
		if query != "" && !(len(query) >= 8 && strings.Trim(query, "0123456789abcdef") == "") {
			prefix := "repeated/site/"
			start := prefix
			if strings.HasPrefix(after, "site:") {
				start += strings.TrimPrefix(after, "site:") + "\x00"
			}
			seen := map[string]bool{}
			inspected := 0
			for it.Seek([]byte(start)); it.ValidForPrefix([]byte(prefix)) && len(v.Families) < limit && inspected < 128; it.Next() {
				if err := ctx.Err(); err != nil {
					return err
				}
				inspected++
				key := string(it.Item().Key())
				name := strings.TrimPrefix(key, prefix)
				v.After = "site:" + name
				if !strings.Contains(name, query) {
					continue
				}
				var h repeatedSite
				if err := read(tx, key, &h); err != nil {
					return err
				}
				if h.Epoch != s.repeatedEpoch {
					continue
				}
				for _, o := range h.Window {
					if o.Family == "" || seen[o.Family] {
						continue
					}
					seen[o.Family] = true
					var f repeatedFamily
					if err := read(tx, "repeated/family/"+o.Family, &f); err == badger.ErrKeyNotFound {
						continue
					} else if err != nil {
						return err
					}
					f.Confirmed = f.Epoch == s.repeatedEpoch && f.SupportSites >= s.repeatedSettings().MinimumSites
					v.Families = append(v.Families, f.Family)
					if len(v.Families) >= limit {
						break
					}
				}
			}
			if !it.ValidForPrefix([]byte(prefix)) {
				v.After = ""
			}
			return nil
		}
		start := "repeated/family/"
		if after != "" {
			start += after + "\x00"
		}
		inspected := 0
		for it.Seek([]byte(start)); it.ValidForPrefix([]byte("repeated/family/")) && len(v.Families) < limit && inspected < 128; it.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			inspected++
			k := string(it.Item().Key())
			var f repeatedFamily
			if err := read(tx, k, &f); err != nil {
				return err
			}
			v.After = f.ID
			if query == "" || strings.Contains(f.ID, query) || strings.Contains(f.Prototype.Site, query) {
				f.Confirmed = f.Epoch == s.repeatedEpoch && f.SupportSites >= s.repeatedSettings().MinimumSites
				v.Families = append(v.Families, f.Family)
			}
		}
		if !it.ValidForPrefix([]byte("repeated/family/")) {
			v.After = ""
		}
		return nil
	})
	return v, err
}
func (s *Store) SetFamilyExempt(ctx context.Context, id string, exempt bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.update(func(tx *badger.Txn) error {
		var f repeatedFamily
		if err := read(tx, "repeated/family/"+id, &f); err != nil {
			return err
		}
		if f.Exempt == exempt {
			return nil
		}
		f.Exempt = exempt
		f.Confirmed = f.Epoch == s.repeatedEpoch && f.SupportSites >= s.repeatedSettings().MinimumSites
		if err := write(tx, "repeated/family/"+id, f); err != nil {
			return err
		}
		if err := s.markRepeatedRouting(tx); err != nil {
			return err
		}
		return s.enqueueRepeatedProjection(tx, repetition.Update{Families: []repetition.Family{f.Family}})
	})
}

func retainRepeatedEvidence(f *repeatedFamily, p repetition.Settings) {
	repetition.RetainEvidence(f, p)
}

type RepeatedMembers struct {
	Hosts []repetition.Host `json:"hosts"`
	After string            `json:"after,omitempty"`
}

func (s *Store) RepeatedMembers(ctx context.Context, family, query, after string, limit int) (out RepeatedMembers, err error) {
	if len(family) != 64 || len(query) > 253 || len(after) > 253 {
		return out, fmt.Errorf("invalid family member query")
	}
	limit = min(100, max(1, limit))
	out.Hosts = []repetition.Host{}
	err = s.view(func(tx *badger.Txn) error {
		prefix := "repeated/member/" + family + "/"
		start := prefix
		if after != "" {
			start += after + "\x00"
		}
		it := tx.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		inspected := 0
		for it.Seek([]byte(start)); it.ValidForPrefix([]byte(prefix)) && len(out.Hosts) < limit && inspected < 128; it.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			inspected++
			key := strings.TrimPrefix(string(it.Item().Key()), prefix)
			out.After = key
			if !strings.Contains(key, strings.ToLower(query)) {
				continue
			}
			var h repeatedSite
			if err := repeatedRead(tx, "repeated/site/"+key, &h); err != nil {
				return err
			}
			if h.Epoch != s.repeatedEpoch {
				continue
			}
			count := 0
			for _, observation := range h.Window {
				if observation.Family == family {
					count++
				}
			}
			if count == 0 {
				continue
			}
			h.FamilyObservations = count
			out.Hosts = append(out.Hosts, h.Host)
		}
		if !it.ValidForPrefix([]byte(prefix)) {
			out.After = ""
		}
		return nil
	})
	return
}

func (s *Store) removeRepeatedPrototype(tx *badger.Txn, f repeatedFamily) error {
	return s.evidenceAnalyzer().RemoveRepeatedPrototype(s.detectorTransaction(tx), f)
}

// Host dominance is computed from the retained canonical-site window. A sibling
// host cannot inherit another host's observations, and subdomains still provide
// only one canonical site's confirmation evidence.
func repeatedHostname(uri string) string {
	_, name, err := report.Normalize(uri)
	if err != nil {
		return ""
	}
	return name
}
func repeatedHostMembership(window []repeatedObservation, uri, canonical, epoch string, settings repetition.Settings) repetition.Host {
	name := repeatedHostname(uri)
	h := repetition.Host{Host: name, Site: canonical, URI: uri, Epoch: epoch}
	counts := map[string]int{}
	for _, o := range window {
		if repeatedHostname(o.URI) != name {
			continue
		}
		h.Samples++
		h.URI = o.URI
		h.Reason = o.Reason
		if o.Eligible {
			h.Eligible++
			if o.Family != "" {
				counts[o.Family]++
			}
		}
	}
	for id, n := range counts {
		ratio := float64(n) / float64(max(1, h.Eligible))
		if ratio >= settings.HostDominance && (ratio > h.Dominance || ratio == h.Dominance && id < h.Family) {
			h.Family = id
			h.Dominance = ratio
		}
	}
	return h
}

func (lookup *EvidenceClassifier) Reference(uri string) (int64, error) { return lookup.reference(uri) }
func (lookup *EvidenceClassifier) Source(id int64) (bool, error)       { return lookup.source(id) }

// ForCandidate bounds decoded provenance state to a small batch cache or the
// current candidate's already-supported provenance vector. Rebuilding a cache
// changes no classification and retains no page content across deliveries.
func (c *EvidenceClassifier) ForCandidate(origins int) *EvidenceClassifier {
	limit := max(32, origins+2)
	if len(c.sources)+origins+2 > limit || len(c.references)+2 > 32 {
		return c.analyzer.NewClassifier(c.tx)
	}
	return c
}

// BuildHostRouting reuses the exact-host membership calculation. Grouping first
// keeps normalization linear in the retained window even with many subdomains.
func BuildHostRouting(window []repetition.Observation, canonical, epoch string, settings repetition.Settings) HostRouting {
	grouped := map[string][]repetition.Observation{}
	for _, observation := range window {
		name := repeatedHostname(observation.URI)
		grouped[name] = append(grouped[name], observation)
	}
	routing := HostRouting{Format: 1, Epoch: epoch, Hosts: map[string]string{}}
	for name, observations := range grouped {
		last := observations[len(observations)-1]
		membership := repeatedHostMembership(observations, last.URI, canonical, epoch, settings)
		routing.Hosts[name] = membership.Family
	}
	return routing
}

// RepeatedHostMembership shares the exact-host calculation with native source
// owners; canonical-site aggregation must not give siblings each other's pages.
func RepeatedHostMembership(window []repetition.Observation, uri, canonical, epoch string, settings repetition.Settings) repetition.Host {
	return repeatedHostMembership(window, uri, canonical, epoch, settings)
}
