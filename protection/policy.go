package protection

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/iakinsey/delver/site"
	_ "github.com/mattn/go-sqlite3"
	"golang.org/x/text/unicode/norm"
	"html"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

var ErrUnavailable = errors.New("protection persistence unavailable")

var ErrChanged = errors.New("protection policy changed; retry operation")
var ErrBlocked = errors.New("destination blocked by workspace protection")

type Target struct {
	Reason   string `json:"reason,omitempty"`
	Site     string `json:"site"`
	Distance int    `json:"distance"`
}
type Incident struct {
	Cleanup       *CleanupProgress  `json:"cleanup,omitempty"`
	SourceName    string            `json:"source_name,omitempty"`
	SourceVersion string            `json:"source_version,omitempty"`
	TargetCount   int               `json:"target_count"`
	Entries       []Entry           `json:"entries,omitempty"`
	ID            string            `json:"id"`
	CrawlID       string            `json:"crawl_id"`
	RunID         string            `json:"run_id"`
	URL           string            `json:"url"`
	RuleID        string            `json:"rule_id"`
	Kind          string            `json:"kind"`
	Created       time.Time         `json:"created"`
	Depth         int               `json:"depth"`
	Revision      int64             `json:"graph_revision"`
	Partial       bool              `json:"partial"`
	Targets       []Target          `json:"targets"`
	State         string            `json:"state"`
	Error         string            `json:"error,omitempty"`
	Progress      map[string]string `json:"progress"`
}
type State struct {
	RecoveryCopies []RecoveryCopy    `json:"recovery_copies"`
	RulesVersion   int               `json:"rules_version"`
	Inspection     *InspectionMemory `json:"inspection,omitempty"`
	Health         string            `json:"health,omitempty"`
	InspectionMiB  int               `json:"inspection_memory_mib"`
	Revision       uint64            `json:"revision"`
	Lists          []List            `json:"lists"`
	Rules          []Rule            `json:"rules"`
	Incidents      []Incident        `json:"incidents"`
}
type flight struct {
	uri    string
	cancel context.CancelFunc
}
type policyIndex struct {
	domains, urls map[string][]string
	quarantines   map[string]string
	unavailable   bool
}

var ErrCancelled = errors.New("protection cleanup cancelled")

type Policy struct {
	recoveryDigest              atomic.Value
	destinationMemo             atomic.Pointer[destinationDigestMemo]
	purgeCancels                map[string]context.CancelFunc
	writeSequence               uint64
	writes                      map[uint64]struct{}
	writesChanged               chan struct{}
	current                     atomic.Pointer[policyIndex]
	persistedRows               map[string]string
	listVersions                map[string]string
	jobEntries                  map[string]bool
	storeError                  error
	healthChanged               chan struct{}
	memoryUsed                  int64
	memoryPeak                  int64
	memoryActive, memoryWaiters int
	memoryWaits, memoryWaitNS   int64
	memoryChanged               chan struct{}
	mu                          sync.RWMutex
	db                          *sql.DB
	state                       State
	domains                     map[string][]string
	urls                        map[string][]string
	quarantines                 map[string]string
	flights                     map[string]flight
	compiledRules               []normalizedRule
}

type normalizedRule struct {
	id       string
	phrases  []string
	context  *contextRule
	negative *phraseContext
}

func Open(path string) (*Policy, error) {
	if e := os.MkdirAll(filepath.Dir(path), 0700); e != nil {
		return nil, e
	}
	db, e := sql.Open("sqlite3", "file:"+path+"?_journal_mode=WAL&_busy_timeout=5000&_synchronous=FULL")
	if e != nil {
		return nil, e
	}
	db.SetMaxOpenConns(1)
	p := &Policy{db: db, state: State{InspectionMiB: 256, Revision: 1, Lists: []List{}, Rules: DefaultRules(), Incidents: []Incident{}}, flights: map[string]flight{}, healthChanged: make(chan struct{}), writes: map[uint64]struct{}{}, purgeCancels: map[string]context.CancelFunc{}, writesChanged: make(chan struct{}), memoryChanged: make(chan struct{}), persistedRows: map[string]string{}, listVersions: map[string]string{}, jobEntries: map[string]bool{}}
	if e = p.loadStorage(); e != nil {
		db.Close()
		return nil, e
	}
	if e = p.upgradeRules(); e != nil {
		db.Close()
		return nil, e
	}
	if p.state.InspectionMiB == 0 {
		p.state.InspectionMiB = 256
	}
	if e = p.persistLocked(); e != nil {
		db.Close()
		return nil, e
	}
	_ = os.Chmod(path, 0600)
	p.reindexLocked()
	return p, nil
}
func (p *Policy) Close() error {
	if p == nil || p.db == nil {
		return nil
	}
	return p.db.Close()
}
func (p *Policy) Snapshot() State {
	p.mu.RLock()
	defer p.mu.RUnlock()
	s := p.state
	s.RecoveryCopies = append([]RecoveryCopy{}, s.RecoveryCopies...)
	memory := p.memorySnapshotLocked()
	s.Inspection = &memory
	s.Lists = append([]List{}, s.Lists...)
	for n := range s.Lists {
		s.Lists[n].Entries = append([]Entry{}, s.Lists[n].Entries...)
	}
	s.Rules = cloneRules(s.Rules)
	s.Incidents = p.incidentsLocked()
	return s
}
func (p *Policy) incidentsLocked() []Incident {
	out := append([]Incident{}, p.state.Incidents...)
	for n := range out {
		out[n].Targets = append([]Target{}, out[n].Targets...)
		out[n].Progress = map[string]string{}
		for k, v := range p.state.Incidents[n].Progress {
			out[n].Progress[k] = v
		}
	}
	return out
}
func (p *Policy) Incidents() []Incident {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.incidentsLocked()
}
func (p *Policy) reindexLocked() {
	p.compiledRules = nil
	for _, rule := range p.state.Rules {
		if !rule.Enabled {
			continue
		}
		prepared := normalizedRule{id: rule.ID, context: compileContext(rule), negative: compilePhraseContext(rule)}
		for _, phrase := range rule.Phrases {
			prepared.phrases = append(prepared.phrases, normalizedText(phrase))
		}
		p.compiledRules = append(p.compiledRules, prepared)
	}
	p.domains = map[string][]string{}
	p.urls = map[string][]string{}

	for _, l := range p.state.Lists {
		if !l.Enabled || l.Updated.IsZero() {
			continue
		}
		for _, e := range l.Entries {
			m := p.urls
			if e.Domain {
				m = p.domains
			}
			m[e.Value] = append(m[e.Value], l.ID)
		}
	}
	p.reindexQuarantinesLocked()
}
func (p *Policy) reindexQuarantinesLocked() {
	p.recoveryDigest.Store("")
	p.quarantines = map[string]string{}
	for _, i := range p.state.Incidents {
		if i.Kind == "restricted" {
			for _, t := range i.Targets {
				p.quarantines[t.Site] = i.ID
			}
		}
	}
	p.current.Store(&policyIndex{p.domains, p.urls, p.quarantines, p.storeError != nil})
}
func (p *Policy) matchLocked(raw string) []string {
	return matchIndex(raw, &policyIndex{p.domains, p.urls, p.quarantines, p.storeError != nil})
}
func matchIndex(raw string, index *policyIndex) []string {
	u, e := normalizedLocation(raw, true)
	if e != nil {
		return []string{"invalid URL"}
	}
	return matchLocation(u, index)
}

// The caller has already validated and normalized this destination. Sharing
// lookup avoids reparsing it solely to reuse the same policy semantics.
func matchLocation(u *url.URL, index *policyIndex) []string {
	if id := index.quarantines[site.Key(u.Hostname())]; id != "" {
		return []string{id}
	}
	matches := []string{}
	if len(index.urls) > 0 {
		matches = append(matches, index.urls[u.String()]...)
	}
	for h := u.Hostname(); h != ""; {
		matches = append(matches, index.domains[h]...)
		at := strings.IndexByte(h, '.')
		if at < 0 {
			break
		}
		h = h[at+1:]
	}
	return matches
}
func (p *Policy) Match(raw string) []string {
	if p == nil {
		return nil
	}
	index := p.current.Load()
	if index == nil {
		return []string{"protection unavailable"}
	}
	return matchIndex(raw, index)
}
func (p *Policy) Check(raw string) error {
	if p == nil {
		return nil
	}
	if e := p.HealthError(); e != nil {
		return e
	}
	if len(p.Match(raw)) > 0 {
		return ErrBlocked
	}
	return nil
}

// CheckOrigin checks only domain blocks and quarantines. A blocked URL (even
// an origin's root page) must never exclude other URLs at that origin.
func (p *Policy) CheckOrigin(raw string) error {
	if p == nil {
		return nil
	}
	index := p.current.Load()
	if index == nil || index.unavailable {
		return ErrUnavailable
	}
	domains := *index
	domains.urls = nil
	if len(matchIndex(raw, &domains)) > 0 {
		return ErrBlocked
	}
	return nil
}

// Guard admits a write before it starts and tracks its completion. Policy
// activation can cancel requests immediately without waiting for a slow sink.
// Cleanup waits for all writes admitted before its fence before deleting data.
func (p *Policy) Guard(raw string, fn func() error) error { return p.GuardMany([]string{raw}, fn) }
func (p *Policy) GuardMany(uris []string, fn func() error) error {
	return p.guardMany(uris, false, fn)
}

// GuardOrigin protects origin-level metadata against domain blocks/quarantines.
// A URL-scoped block must not prevent maintenance of the origin's other URLs.
// HTTP requests and URL-bearing results must continue using Guard/GuardMany.
func (p *Policy) GuardOrigin(origin string, fn func() error) error {
	return p.guardMany([]string{origin}, true, fn)
}

func (p *Policy) guardMany(uris []string, originOnly bool, fn func() error) error {
	if p == nil {
		return fn()
	}
	// Match immutable policy snapshots outside the write-registration lock.
	// Activation and write admission still serialize at registerWrite: a stale
	// snapshot can never authorize a write or return an obsolete block result.
	refs := uris
	if len(uris) > 8 {
		refs = make([]string, 0, len(uris))
		checked := make(map[string]struct{}, min(len(uris), 1024))
		for _, raw := range uris {
			if _, duplicate := checked[raw]; duplicate {
				continue
			}
			if len(checked) < 1024 {
				checked[raw] = struct{}{}
			}
			refs = append(refs, raw)
		}
	}
	var id uint64
	for {
		index := p.current.Load()
		blocked := false
		if index != nil && !index.unavailable {
			matching := index
			if originOnly {
				domains := *index
				domains.urls = nil
				matching = &domains
			}
			for _, raw := range refs {
				if raw != "" && len(matchIndex(raw, matching)) > 0 {
					blocked = true
					break
				}
			}
		}
		var err error
		id, err = p.registerWrite(index, blocked)
		if errors.Is(err, ErrChanged) {
			continue
		}
		if err != nil {
			return err
		}
		break
	}
	defer p.releaseRegisteredWrite(id)
	return fn()
}

// registerWrite is the linearization point shared with policy activation.
// No matching or I/O occurs while holding this lock.
func (p *Policy) registerWrite(index *policyIndex, blocked bool) (uint64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.storeError != nil {
		return 0, ErrUnavailable
	}
	if p.current.Load() != index {
		return 0, ErrChanged
	}
	if index == nil || index.unavailable {
		return 0, ErrUnavailable
	}
	if blocked {
		return 0, ErrBlocked
	}
	p.writeSequence++
	id := p.writeSequence
	p.writes[id] = struct{}{}
	return id, nil
}

func (p *Policy) WaitWrites(ctx context.Context) error {
	p.mu.RLock()
	fence := p.writeSequence
	p.mu.RUnlock()
	for {
		p.mu.RLock()
		busy := false
		for id := range p.writes {
			if id <= fence {
				busy = true
				break
			}
		}
		changed := p.writesChanged
		p.mu.RUnlock()
		if !busy {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}
func (p *Policy) Begin(parent context.Context, raw string) (context.Context, func(), error) {
	ctx, cancel := context.WithCancel(parent)
	if p == nil {
		return ctx, cancel, nil
	}
	p.mu.Lock()
	if p.storeError != nil {
		p.mu.Unlock()
		cancel()
		return ctx, func() {}, ErrUnavailable
	}
	if len(p.matchLocked(raw)) > 0 {
		p.mu.Unlock()
		cancel()
		return ctx, func() {}, ErrBlocked
	}
	id := uuid.NewString()
	p.flights[id] = flight{raw, cancel}
	p.mu.Unlock()
	return ctx, func() { cancel(); p.mu.Lock(); delete(p.flights, id); p.mu.Unlock() }, nil
}
func (p *Policy) cancelLocked() {
	for _, f := range p.flights {
		if p.storeError != nil || len(p.matchLocked(f.uri)) > 0 {
			f.cancel()
		}
	}
}
func (p *Policy) Update(revision uint64, lists []List, rules []Rule) error {
	return p.update(revision, lists, rules, nil)
}
func (p *Policy) Activate(revision uint64, lists []List, rules []Rule, source List) error {
	var job *Incident
	if source.Enabled && !source.Updated.IsZero() {
		job = &Incident{SourceName: source.Name, SourceVersion: source.Version, ID: uuid.NewString(), Kind: "blocklist", RuleID: source.ID, Created: time.Now().UTC(), State: "pending", Progress: map[string]string{"targets": "captured"}, Targets: []Target{}, Entries: append([]Entry{}, source.Entries...)}
	}
	return p.update(revision, lists, rules, job)
}
func (p *Policy) update(revision uint64, lists []List, rules []Rule, job *Incident) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if revision != p.state.Revision {
		return fmt.Errorf("protection revision conflict")
	}
	seen := map[string]bool{}
	for _, l := range lists {
		if l.ID == "" || seen[l.ID] || strings.TrimSpace(l.Name) == "" {
			return fmt.Errorf("unique list ID and name required")
		}
		seen[l.ID] = true
		d, e := time.ParseDuration(l.Refresh)
		if e != nil || d < 5*time.Minute || d > 30*24*time.Hour {
			return fmt.Errorf("refresh must be between 5m and 720h")
		}
		if l.URL != "" {
			if _, e := NormalizeDestination(l.URL); e != nil {
				return e
			}
		}
	}
	seen = map[string]bool{}
	for _, r := range rules {
		if err := validateContext(r); err != nil {
			return err
		}
		if r.ID == "" || seen[r.ID] || (r.Mode != "context" && len(r.Phrases) == 0) {
			return fmt.Errorf("unique rule ID and phrases required")
		}
		seen[r.ID] = true
		for _, v := range r.Phrases {
			v = strings.TrimSpace(v)
			letters := 0
			for _, r := range normalizedText(v) {
				if unicode.IsLetter(r) || unicode.IsDigit(r) {
					letters++
				}
			}
			if letters < 8 || utf8.RuneCountInString(v) > 1024 {
				return fmt.Errorf("rule phrases must contain 8–1024 characters")
			}
		}
	}
	old := p.state
	for n := range lists {
		if lists[n].Version == "" {
			lists[n].Version = entryVersion(lists[n].Entries)
		}
	}
	p.state.Incidents = append([]Incident{}, p.state.Incidents...)
	enabled := map[string]bool{}
	versions := map[string]string{}
	for _, list := range lists {
		enabled[list.ID] = list.Enabled
		versions[list.ID] = list.Version
	}
	for n, i := range p.state.Incidents {
		if i.Kind == "blocklist" && (!enabled[i.RuleID] || i.SourceVersion != "" && i.SourceVersion != versions[i.RuleID]) && i.State != "completed" && i.State != "cancelled" {
			i.State = "cancelled"
			i.Error = ""
			i.Entries = nil
			p.state.Incidents[n] = i
		}
	}
	p.state.Lists = lists
	if job != nil {
		p.state.Incidents = append(p.state.Incidents, *job)
	}
	p.state.Rules = cloneRules(rules)
	for _, r := range rules {
		if r.Mode == "context" || len(r.Exclusions) > 0 {
			p.state.RulesVersion = 2
		}
	}
	p.state.Revision++
	if e := p.persistLocked(); e != nil {
		p.state = old
		return e
	}
	p.reindexLocked()
	for _, i := range p.state.Incidents {
		if i.State == "cancelled" {
			if cancel := p.purgeCancels[i.ID]; cancel != nil {
				cancel()
			}
		}
	}
	p.cancelLocked()
	return nil
}
func (p *Policy) Trigger(raw, rule, crawl, run string, depth int) (Incident, error) {
	p.mu.Lock()
	if id := p.quarantines[site.Key(raw)]; id != "" {
		for _, i := range p.state.Incidents {
			if i.ID == id {
				p.mu.Unlock()
				return i, ErrBlocked
			}
		}
	}
	sourceName := ""
	sourceVersion := "1"
	for _, r := range p.state.Rules {
		if r.ID == rule {
			sourceName = r.Name
			if r.Version > 0 {
				sourceVersion = fmt.Sprint(r.Version)
			}
			break
		}
	}
	location, _ := NormalizeDestination(raw)
	i := Incident{SourceVersion: sourceVersion, SourceName: sourceName, ID: uuid.NewString(), CrawlID: crawl, RunID: run, URL: location, RuleID: rule, Kind: "restricted", Created: time.Now().UTC(), Depth: depth, Targets: []Target{{Site: site.Key(raw), Reason: "detected_site"}}, State: "pending", Progress: map[string]string{}}
	p.state.Incidents = append(p.state.Incidents, copyIncident(i, 0, len(i.Targets)))
	// Keep the in-memory deny even on disk failure, and return the persistence error.
	e := p.persistLocked()
	p.reindexQuarantinesLocked()
	p.cancelLocked()
	p.mu.Unlock()
	if e != nil {
		return i, e
	}
	return i, ErrBlocked
}
func (p *Policy) SetIncident(i Incident) error {
	if i.Cleanup != nil {
		copy := *i.Cleanup
		i.Cleanup = &copy
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for n, v := range p.state.Incidents {
		if v.ID == i.ID {
			if v.State == "cancelled" {
				return ErrCancelled
			}
			// Captured propagation targets are immutable. Metadata updates and
			// retries cannot replace them with a graph recalculated after deletion.
			if v.Progress["targets"] == "captured" {
				i.Targets = v.Targets
				i.Revision = v.Revision
				i.Partial = v.Partial
				i.Depth = v.Depth
			}

			progress := map[string]string{}
			for key, value := range i.Progress {
				progress[key] = value
			}
			i.Progress = progress
			changed := v.Kind != i.Kind || len(v.Targets) != len(i.Targets)
			sameTargets := len(i.Targets) == 0 || len(v.Targets) > 0 && &i.Targets[0] == &v.Targets[0]
			if !changed && !sameTargets {
				for n := range i.Targets {
					if i.Targets[n] != v.Targets[n] {
						changed = true
						break
					}
				}
			}
			if changed {
				i.Targets = append([]Target{}, i.Targets...)
			}
			p.state.Incidents[n] = i
			if changed {
				p.recoveryDigest.Store("")
			}
			if i.State == "completed" && (i.Kind == "restricted" || i.Kind == "blocklist") && p.pendingRecoveryLocked() > 0 {
				i.State = "waiting_for_recovery"
				i.Progress["recovery_copies"] = "pending"
				p.state.Incidents[n] = i
			}
			e := p.persistLocked()
			if e != nil && i.State == "completed" {
				p.state.Incidents[n] = v
			}
			if changed {
				p.reindexQuarantinesLocked()
				p.cancelLocked()
			}
			return e
		}
	}
	return fmt.Errorf("incident not found")
}

func normalizedText(s string) string {
	s = stripTagText(s)
	s = html.UnescapeString(s)
	s = strings.ToLower(norm.NFKC.String(s))
	return normalizedWhitespace(s)
}

// normalizedWhitespace is equivalent to Join(Fields(s), " ") without a slice
// of every word. Ordinary single-spaced text needs no additional allocation.
func normalizedWhitespace(s string) string {
	s = strings.TrimSpace(s)
	previousSpace := false
	for _, r := range s {
		space := false
		if r < utf8.RuneSelf {
			space = r == ' ' || r >= '\t' && r <= '\r'
		} else {
			space = unicode.IsSpace(r)
		}
		if space && (r != ' ' || previousSpace) {
			var out strings.Builder
			out.Grow(len(s))
			start := -1
			for at, value := range s {
				space := false
				if value < utf8.RuneSelf {
					space = value == ' ' || value >= '\t' && value <= '\r'
				} else {
					space = unicode.IsSpace(value)
				}
				if space {
					if start >= 0 {
						if out.Len() > 0 {
							out.WriteByte(' ')
						}
						out.WriteString(s[start:at])
						start = -1
					}
				} else if start < 0 {
					start = at
				}
			}
			if start >= 0 {
				if out.Len() > 0 {
					out.WriteByte(' ')
				}
				out.WriteString(s[start:])
			}
			return out.String()
		}
		previousSpace = space
	}
	return s
}
func (p *Policy) Inspect(raw string, body []byte, crawl, run string, depth int) error {
	if p == nil {
		return nil
	}
	u, _ := url.PathUnescape(raw)
	return p.inspectNormalizedURL(raw, body, normalizedText(u), crawl, run, depth)
}

func (p *Policy) inspectNormalizedURL(raw string, body []byte, normalizedURL, crawl, run string, depth int) error {
	if p == nil {
		return nil
	}
	if e := p.Check(raw); e != nil {
		return e
	}
	a := p.assess(raw, body, "", normalizedURL, true)
	if a.Disposition == "block" {
		_, e := p.Trigger(raw, a.RuleID, crawl, run, depth)
		return e
	}
	if a.Disposition == "review" {
		return p.RecordReview(raw, a, crawl, run)
	}

	return nil
}

// Equivalent to phraseMatches(left+" "+right, phrase), without copying the
// complete inspection window. Boundary matches must cross the inserted space.
func phraseMatchesJoined(left, right, phrase string) bool {
	if phrase == "" {
		return false
	}
	if phraseMatches(left, phrase) || phraseMatches(right, phrase) {
		return true
	}
	for at := 0; at < len(phrase); at++ {
		if phrase[at] != ' ' || at > len(left) || len(phrase)-at-1 > len(right) {
			continue
		}
		rest := len(phrase) - at - 1
		if !strings.HasSuffix(left, phrase[:at]) || !strings.HasPrefix(right, phrase[at+1:]) {
			continue
		}
		before, after := false, false
		if len(left) > at {
			r, _ := utf8.DecodeLastRuneInString(left[:len(left)-at])
			before = unicode.IsLetter(r) || unicode.IsDigit(r)
		}
		if len(right) > rest {
			r, _ := utf8.DecodeRuneInString(right[rest:])
			after = unicode.IsLetter(r) || unicode.IsDigit(r)
		}
		if !before && !after {
			return true
		}
	}
	return false
}

func phraseMatches(text, phrase string) bool {
	if phrase == "" {
		return false
	}
	for len(text) >= len(phrase) {
		at := strings.Index(text, phrase)
		if at < 0 {
			return false
		}
		end := at + len(phrase)
		before, after := false, false
		if at > 0 {
			r, _ := utf8.DecodeLastRuneInString(text[:at])
			before = unicode.IsLetter(r) || unicode.IsDigit(r)
		}
		if end < len(text) {
			r, _ := utf8.DecodeRuneInString(text[end:])
			after = unicode.IsLetter(r) || unicode.IsDigit(r)
		}
		if !before && !after {
			return true
		}
		text = text[at+1:]
	}
	return false
}
