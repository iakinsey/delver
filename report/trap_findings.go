package report

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
)

func (s *Store) ensureTrapFindings() error {
	_, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS trap_findings(id TEXT PRIMARY KEY,site TEXT NOT NULL,host TEXT NOT NULL,status TEXT NOT NULL,latest INTEGER NOT NULL,mechanisms TEXT NOT NULL,payload BLOB NOT NULL);
 CREATE INDEX IF NOT EXISTS trap_findings_order ON trap_findings(latest DESC,id DESC);
 CREATE INDEX IF NOT EXISTS trap_findings_status ON trap_findings(status,latest DESC,id DESC);
 CREATE INDEX IF NOT EXISTS trap_findings_host ON trap_findings(host,latest DESC,id DESC);
 CREATE INDEX IF NOT EXISTS trap_findings_site ON trap_findings(site,latest DESC,id DESC);
 CREATE INDEX IF NOT EXISTS trap_findings_family ON trap_findings(json_extract(CAST(payload AS TEXT),'$.family'),latest DESC,id DESC);
 CREATE INDEX IF NOT EXISTS trap_findings_survey ON trap_findings(json_extract(CAST(payload AS TEXT),'$.survey.status'),latest DESC,id DESC);
 CREATE TABLE IF NOT EXISTS trap_finding_signals(finding_id TEXT NOT NULL,mechanism TEXT NOT NULL,PRIMARY KEY(finding_id,mechanism));
 CREATE INDEX IF NOT EXISTS trap_finding_mechanism ON trap_finding_signals(mechanism,finding_id);
 CREATE TABLE IF NOT EXISTS trap_schema(id INTEGER PRIMARY KEY CHECK(id=1),version INTEGER NOT NULL);
 INSERT INTO trap_schema(id,version) VALUES(1,1) ON CONFLICT(id) DO NOTHING;`)
	if err != nil {
		return err
	}
	var version int
	if err = s.db.QueryRow("SELECT version FROM trap_schema WHERE id=1").Scan(&version); err != nil {
		return err
	}
	if version != 1 {
		return errors.New("unsupported trap report schema")
	}
	return nil
}
func prepareFindingUpdate(policy *protection.Policy, u TrapUpdate) (*TrapUpdate, []string, error) {
	f := *u.Finding
	if u.Decision != nil || u.Site != f.Site || f.ID != trap.FindingID(f.Origin, f.Pattern) || len(f.Site) > 253 || site.Key(site.HTTPURL(f.Site)) != f.Site || len(f.Pattern) > 8192 || f.Version != 1 || len(f.Signals) > 16 || len(f.Transitions) > 16 || len(f.Examples) > 8 {
		return nil, nil, errors.New("invalid bounded trap finding")
	}
	if err := f.Settings.Validate(); err != nil {
		return nil, nil, err
	}
	switch f.Status {
	case "suspected", "confirmed", "suppressed", "inconclusive", "exempt", "sample_complete", "budget_exhausted":
	default:
		return nil, nil, errors.New("invalid trap finding status")
	}
	refs := append([]string{site.HTTPURL(f.Site), f.Origin}, f.Examples...)
	if f.Gateway != nil {
		decision := trap.Decision{Site: f.Site, Gateway: f.Gateway}
		clean, locations, e := filterTrapUpdates(policy, []TrapUpdate{{Site: f.Site, Decision: &decision}})
		if e != nil {
			return nil, nil, e
		}
		if len(clean) == 0 || clean[0].Decision == nil {
			return nil, nil, nil
		}
		f.Gateway = clean[0].Decision.Gateway
		refs = append(refs, locations...)
	}
	for _, ref := range refs {
		if err := policy.Check(ref); errors.Is(err, protection.ErrBlocked) {
			return nil, nil, nil
		} else if err != nil {
			return nil, nil, err
		}
	}
	// The report is a projection, never a second observation window.
	f.Observations = nil
	raw, err := json.Marshal(f)
	if err != nil || len(raw) > 32<<10 {
		return nil, nil, errors.New("trap report metadata exceeds limit")
	}
	return &TrapUpdate{Site: f.Site, Finding: &f}, refs, nil
}
func applyFindingTx(ctx context.Context, tx *sql.Tx, f trap.Finding) error {
	u, e := url.Parse(f.Origin)
	if e != nil || u.Hostname() == "" {
		return errors.New("trap finding origin required")
	}
	raw, e := json.Marshal(f)
	if e != nil {
		return e
	}
	mechanisms := ","
	for _, v := range f.Signals {
		mechanisms += v.Mechanism + ","
	}
	result, e := tx.ExecContext(ctx, `INSERT INTO trap_findings(id,site,host,status,latest,mechanisms,payload) VALUES(?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET site=excluded.site,host=excluded.host,status=excluded.status,latest=excluded.latest,mechanisms=excluded.mechanisms,payload=excluded.payload WHERE excluded.latest>=trap_findings.latest AND excluded.payload<>trap_findings.payload`, f.ID, f.Site, u.Hostname(), f.Status, f.Latest, mechanisms, raw)
	if e != nil {
		return e
	}
	n, e := result.RowsAffected()
	if e != nil || n == 0 {
		return e
	}
	if _, e = tx.ExecContext(ctx, `DELETE FROM trap_finding_signals WHERE finding_id=?`, f.ID); e != nil {
		return e
	}
	seen := map[string]bool{}
	for _, signal := range f.Signals {
		if seen[signal.Mechanism] {
			continue
		}
		seen[signal.Mechanism] = true
		if _, e = tx.ExecContext(ctx, `INSERT INTO trap_finding_signals(finding_id,mechanism) VALUES(?,?)`, f.ID, signal.Mechanism); e != nil {
			return e
		}
	}
	return nil
}
func findingMatches(f trap.Finding, match func(string) bool) bool {
	if match(site.HTTPURL(f.Site)) || match(f.Origin) {
		return true
	}
	for _, u := range f.Examples {
		if match(u) {
			return true
		}
	}
	if f.Gateway != nil {
		if match(f.Gateway.Destination) {
			return true
		}
		for _, u := range f.Gateway.Representatives {
			if match(u) {
				return true
			}
		}
	}
	return false
}

type TrapQuery struct {
	Family    string `json:"family"`
	Host      string `json:"host"`
	Status    string `json:"status"`
	Mechanism string `json:"mechanism"`
	After     string `json:"after"`
	From      int64  `json:"from"`
	To        int64  `json:"to"`
	Limit     int    `json:"limit"`
}
type TrapPage struct {
	Indexing bool             `json:"indexing"`
	Rows     []trap.Finding   `json:"rows"`
	Next     string           `json:"next"`
	Counts   map[string]int64 `json:"counts"`
}
type trapCursor struct {
	Filter string `json:"filter"`
	At     int64  `json:"at"`
	ID     string `json:"id"`
}

func (s *Store) ReadTrapFindings(ctx context.Context, q TrapQuery) (TrapPage, error) {
	out := TrapPage{Rows: []trap.Finding{}, Counts: map[string]int64{}}
	if q.Limit == 0 {
		q.Limit = 50
	}
	if q.Limit < 1 || q.Limit > 200 || len(q.Host) > 253 || len(q.Family) > 64 || len(q.Status) > 40 || len(q.Mechanism) > 80 || len(q.After) > 256 || q.From < 0 || q.To < 0 || q.To != 0 && q.From > q.To {
		return out, errors.New("invalid bounded trap query")
	}
	q.Host = strings.ToLower(q.Host)
	filterQuery := q
	filterQuery.After = ""
	filterQuery.Limit = 0
	filterRaw, _ := json.Marshal(filterQuery)
	filter := fmt.Sprintf("%x", sha256.Sum256(filterRaw))
	where := []string{"1=1"}
	args := []interface{}{}
	if q.Host != "" {
		where = append(where, "host=?")
		args = append(args, strings.ToLower(q.Host))
	}
	if q.Family != "" {
		where = append(where, "json_extract(CAST(payload AS TEXT),'$.family')=?")
		args = append(args, q.Family)
	}
	if q.Status != "" {
		if q.Status == "sample_complete" || q.Status == "budget_exhausted" {
			where = append(where, "json_extract(CAST(payload AS TEXT),'$.survey.status')=?")
		} else {
			where = append(where, "status=?")
		}
		args = append(args, q.Status)
	}
	if q.Mechanism != "" {
		where = append(where, "id IN (SELECT finding_id FROM trap_finding_signals WHERE mechanism=?)")
		args = append(args, q.Mechanism)
	}
	if q.From != 0 {
		where = append(where, "latest>=?")
		args = append(args, q.From)
	}
	if q.To != 0 {
		where = append(where, "latest<=?")
		args = append(args, q.To)
	}
	if q.After != "" {
		raw, e := base64.RawURLEncoding.DecodeString(q.After)
		var c trapCursor
		if e != nil || json.Unmarshal(raw, &c) != nil || len(c.ID) != 64 || c.Filter != filter {
			return out, errors.New("invalid trap cursor")
		}
		where = append(where, "(latest<? OR (latest=? AND id<?))")
		args = append(args, c.At, c.At, c.ID)
	}
	args = append(args, q.Limit+1)
	rows, e := s.db.QueryContext(ctx, `SELECT payload FROM trap_findings WHERE `+strings.Join(where, " AND ")+` ORDER BY latest DESC,id DESC LIMIT ?`, args...)
	if e != nil {
		return out, e
	}
	var last trap.Finding
	count := 0
	hasMore := false
	for rows.Next() {
		if count == q.Limit {
			hasMore = true
			break
		}
		var raw []byte
		if e = rows.Scan(&raw); e != nil {
			rows.Close()
			return out, e
		}
		var f trap.Finding
		if e = json.Unmarshal(raw, &f); e != nil {
			rows.Close()
			return out, e
		}
		last = f
		count++
		clean, _, err := prepareFindingUpdate(s.policy, TrapUpdate{Site: f.Site, Finding: &f})
		if err != nil {
			rows.Close()
			return out, err
		}
		if clean != nil {
			out.Rows = append(out.Rows, *clean.Finding)
		}
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return out, e
	}
	if hasMore {
		raw, _ := json.Marshal(trapCursor{At: last.Latest, ID: last.ID, Filter: filter})
		out.Next = base64.RawURLEncoding.EncodeToString(raw)
	}
	counts, e := s.db.QueryContext(ctx, `SELECT status,count(*) FROM trap_findings GROUP BY status
 UNION ALL SELECT json_extract(CAST(payload AS TEXT),'$.survey.status'),count(*) FROM trap_findings
 WHERE json_extract(CAST(payload AS TEXT),'$.survey.status') IN ('sample_complete','budget_exhausted')
 GROUP BY json_extract(CAST(payload AS TEXT),'$.survey.status')`)
	if e != nil {
		return out, e
	}
	defer counts.Close()
	for counts.Next() {
		var status string
		var n int64
		if e = counts.Scan(&status, &n); e != nil {
			return out, e
		}
		out.Counts[status] = n
	}
	return out, counts.Err()
}
func (s *Store) ReadTrapFinding(ctx context.Context, id string) (*trap.Finding, error) {
	if len(id) != 64 {
		return nil, errors.New("trap finding ID required")
	}
	var raw []byte
	if e := s.db.QueryRowContext(ctx, `SELECT payload FROM trap_findings WHERE id=?`, id).Scan(&raw); e != nil {
		return nil, e
	}
	var f trap.Finding
	if e := json.Unmarshal(raw, &f); e != nil {
		return nil, e
	}
	clean, _, e := prepareFindingUpdate(s.policy, TrapUpdate{Site: f.Site, Finding: &f})
	if e != nil {
		return nil, e
	}
	if clean == nil {
		return nil, sql.ErrNoRows
	}
	return clean.Finding, nil
}
func (s *Store) purgeTrapFindings(ctx context.Context, match func(string) bool, remove bool) error {
	after := ""
	for {
		rows, e := s.db.QueryContext(ctx, `SELECT id,payload FROM trap_findings WHERE id>? ORDER BY id LIMIT 128`, after)
		if e != nil {
			return e
		}
		ids := []string{}
		n := 0
		for rows.Next() {
			var id string
			var raw []byte
			if e = rows.Scan(&id, &raw); e != nil {
				rows.Close()
				return e
			}
			after = id
			n++
			var f trap.Finding
			if e = json.Unmarshal(raw, &f); e != nil {
				rows.Close()
				return e
			}
			if findingMatches(f, match) {
				ids = append(ids, id)
			}
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
		if !remove && len(ids) > 0 {
			return fmt.Errorf("matching trap findings remain")
		}
		if len(ids) > 0 {
			if e = s.batch(ctx, func(tx *sql.Tx) error {
				for _, id := range ids {
					if _, e := tx.ExecContext(ctx, `DELETE FROM trap_finding_signals WHERE finding_id=?`, id); e != nil {
						return e
					}
					if _, e := tx.ExecContext(ctx, `DELETE FROM trap_findings WHERE id=?`, id); e != nil {
						return e
					}
				}
				return nil
			}); e != nil {
				return e
			}
		}
		protection.CleanupScanned(ctx, int64(n))
		if n < 128 {
			return nil
		}
	}
}

// LegacyTrapFinding exposes the existing assessment without claiming any newly
// introduced signal was evaluated. Its scope remains the original whole site.
func LegacyTrapFinding(d trap.Decision) trap.Finding {
	origin := site.HTTPURL(d.Site)
	f := trap.Finding{Family: d.Family, Gateway: d.Gateway, ID: trap.FindingID(origin, "*"), Site: d.Site, Origin: origin, Pattern: "*", Version: 1, Status: "suppressed", Reason: d.Reason, First: max(0, d.At.Unix()), Latest: max(0, d.At.Unix()), Samples: d.Samples, Coverage: "legacy_site_assessment", Signals: []trap.Signal{
		{Group: "content_redundancy", Mechanism: "shared_structure", Value: d.Similarity, Threshold: d.Settings.Similarity, Samples: d.Samples, Windows: 2, Enforceable: true, Met: d.Similarity >= d.Settings.Similarity},
		{Group: "discovery_yield", Mechanism: "low_discovery_novelty", Value: d.Novelty, Threshold: d.Settings.Novelty, Samples: d.Samples, Windows: 2, Enforceable: true, Met: d.Novelty <= d.Settings.Novelty},
		{Group: "url_generation", Mechanism: "repeated_link_patterns", Value: d.Redundancy, Threshold: d.Settings.Redundancy, Samples: d.Samples, Windows: 2, Enforceable: true, Met: d.Redundancy >= d.Settings.Redundancy},
	}}
	if d.Samples == 0 {
		f.Signals = nil
	}
	if d.Gateway != nil {
		f.Signals = []trap.Signal{{Group: "navigation_topology", Mechanism: "gateway_convergence", Value: float64(d.Gateway.Members), Threshold: 3, Samples: d.Samples, Enforceable: true, Met: true}}
	}
	return f
}

// BackfillTrapFindings advances one additive, restart-safe 128-row projection.
// It does not scan URLs, reopen the frontier or invent historical observations.
func (s *Store) BackfillTrapFindings(ctx context.Context) (bool, error) {
	fence := s.policy.WriteFence()
	cursor, e := s.Progress(ctx, "trap_findings_v1")
	if e != nil {
		return false, e
	}
	if cursor == "done" {
		return true, nil
	}
	rows, next, e := s.ReadTrapDecisions(ctx, cursor, 128)
	if e != nil {
		return false, e
	}
	updates := make([]TrapUpdate, 0, len(rows))
	for _, d := range rows {
		f := LegacyTrapFinding(d)
		updates = append(updates, TrapUpdate{Site: d.Site, Finding: &f})
	}
	clean, refs, e := filterTrapUpdates(s.policy, updates)
	if e != nil {
		return false, e
	}
	done := next == cursor
	if done {
		next = "done"
	}
	e = s.policy.GuardMany(refs, func() error {
		if e := fence(); e != nil {
			return e
		}
		return s.batch(ctx, func(tx *sql.Tx) error {
			for _, update := range clean {
				var raw []byte
				e := tx.QueryRowContext(ctx, `SELECT payload FROM trap_decisions WHERE site=?`, update.Site).Scan(&raw)
				if errors.Is(e, sql.ErrNoRows) {
					continue
				}
				if e != nil {
					return e
				}
				var current trap.Decision
				if e = json.Unmarshal(raw, &current); e != nil {
					return e
				}
				original, _ := json.Marshal(update.Finding)
				now, _ := json.Marshal(LegacyTrapFinding(current))
				// Restore, purge and newer live projections may have committed
				// since the bounded source read. Never recreate their old finding.
				if !bytes.Equal(original, now) {
					continue
				}
				if e = applyFindingTx(ctx, tx, *update.Finding); e != nil {
					return e
				}
			}
			_, e := tx.ExecContext(ctx, `INSERT INTO progress(key,value) VALUES('trap_findings_v1',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, next)
			return e
		})
	})
	return done, e
}
