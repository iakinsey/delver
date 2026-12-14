package report

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
)

type TrapUpdate struct {
	Site     string         `json:"site"`
	Decision *trap.Decision `json:"decision,omitempty"`
	Finding  *trap.Finding  `json:"finding,omitempty"`
}

func (s *Store) ensureTrapDecisions() error {
	_, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS trap_decisions(site TEXT PRIMARY KEY,payload BLOB NOT NULL)`)
	if err != nil {
		return err
	}
	return s.ensureTrapFindings()
}

func filterTrapUpdates(policy *protection.Policy, updates []TrapUpdate) ([]TrapUpdate, []string, error) {
	if len(updates) > 128 {
		return nil, nil, errors.New("bounded trap report updates required")
	}
	out := make([]TrapUpdate, 0, len(updates))
	var refs []string
	for _, update := range updates {
		if update.Finding != nil {
			clean, locations, err := prepareFindingUpdate(policy, update)
			if err != nil {
				return nil, nil, err
			}
			if clean != nil {
				out = append(out, *clean)
				refs = append(refs, locations...)
			}
			continue
		}
		if update.Site == "" || len(update.Site) > 253 || site.Key(site.HTTPURL(update.Site)) != update.Site {
			return nil, nil, errors.New("canonical trap report site required")
		}
		if update.Decision == nil {
			out = append(out, update)
			continue
		}
		d := *update.Decision
		if d.Site != update.Site || len(d.Reason) > 256 || len(d.Family) > 128 {
			return nil, nil, errors.New("invalid trap report identity")
		}
		if err := policy.Check(site.HTTPURL(d.Site)); errors.Is(err, protection.ErrBlocked) {
			out = append(out, TrapUpdate{Site: update.Site})
			continue
		} else if err != nil {
			return nil, nil, err
		}
		refs = append(refs, site.HTTPURL(d.Site))
		if d.Gateway != nil {
			g := *d.Gateway
			if len(g.Representatives) > 16 {
				return nil, nil, errors.New("bounded gateway metadata required")
			}
			g.Representatives = nil
			keep := func(raw string) (bool, error) {
				if len(raw) > 8192 {
					return false, errors.New("oversized gateway location")
				}
				location := raw
				if !strings.Contains(location, "://") {
					location = site.HTTPURL(location)
				}
				if err := policy.Check(location); errors.Is(err, protection.ErrBlocked) {
					return false, nil
				} else if err != nil {
					return false, err
				}
				refs = append(refs, location)
				return true, nil
			}
			if g.Destination != "" {
				allowed, err := keep(g.Destination)
				if err != nil {
					return nil, nil, err
				}
				if !allowed {
					g.Destination = ""
				}
			}
			for _, raw := range d.Gateway.Representatives {
				allowed, err := keep(raw)
				if err != nil {
					return nil, nil, err
				}
				if allowed {
					g.Representatives = append(g.Representatives, raw)
				}
			}
			d.Gateway = &g
		}
		raw, err := json.Marshal(d)
		if err != nil || len(raw) > 32<<10 {
			return nil, nil, errors.New("oversized trap metadata")
		}
		out = append(out, TrapUpdate{Site: update.Site, Decision: &d})
	}
	return out, refs, nil
}

func applyTrapUpdatesTx(ctx context.Context, tx *sql.Tx, updates []TrapUpdate) error {
	changed := false
	for _, update := range updates {
		if update.Finding != nil {
			if err := applyFindingTx(ctx, tx, *update.Finding); err != nil {
				return err
			}
			changed = true
			continue
		}
		var result sql.Result
		var err error
		if update.Decision == nil {
			result, err = tx.ExecContext(ctx, `DELETE FROM trap_decisions WHERE site=?`, update.Site)
			if err == nil {
				id := trap.FindingID(site.HTTPURL(update.Site), "*")
				_, err = tx.ExecContext(ctx, `DELETE FROM trap_finding_signals WHERE finding_id=?`, id)
				if err == nil {
					_, err = tx.ExecContext(ctx, `DELETE FROM trap_findings WHERE id=?`, id)
				}
			}
		} else {
			raw, e := json.Marshal(update.Decision)
			if e != nil {
				return e
			}
			result, err = tx.ExecContext(ctx, `INSERT INTO trap_decisions(site,payload) VALUES(?,?) ON CONFLICT(site) DO UPDATE SET payload=excluded.payload WHERE trap_decisions.payload<>excluded.payload`, update.Site, raw)
			if err == nil {
				err = applyFindingTx(ctx, tx, LegacyTrapFinding(*update.Decision))
			}
		}
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		changed = changed || n > 0
	}
	if changed {
		_, err := tx.ExecContext(ctx, `UPDATE meta SET revision=revision+1 WHERE id=1`)
		return err
	}
	return nil
}

// ApplyTrapDecisions imports bounded legacy metadata. Live owners use the same
// row application inside their existing source/cursor transaction.
func (s *Store) ApplyTrapDecisions(ctx context.Context, updates []TrapUpdate) error {
	clean, refs, err := filterTrapUpdates(s.policy, updates)
	if err != nil {
		return err
	}
	return s.policy.GuardMany(refs, func() error {
		return s.batch(ctx, func(tx *sql.Tx) error { return applyTrapUpdatesTx(ctx, tx, clean) })
	})
}

func (s *Store) ReadTrapDecisions(ctx context.Context, after string, limit int) ([]trap.Decision, string, error) {
	if limit < 1 || limit > 128 || len(after) > 253 {
		return nil, "", fmt.Errorf("bounded trap report query required")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT site,payload FROM trap_decisions WHERE site>? ORDER BY site LIMIT ?`, after, limit)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := []trap.Decision{}
	cursor := after
	for rows.Next() {
		var raw []byte
		if err = rows.Scan(&cursor, &raw); err != nil {
			return nil, "", err
		}
		var d trap.Decision
		if err = json.Unmarshal(raw, &d); err != nil {
			return nil, "", err
		}
		if err = s.policy.Check(site.HTTPURL(d.Site)); errors.Is(err, protection.ErrBlocked) {
			continue
		} else if err != nil {
			return nil, "", err
		}
		clean, _, e := filterTrapUpdates(s.policy, []TrapUpdate{{Site: d.Site, Decision: &d}})
		if e != nil {
			return nil, "", e
		}
		if len(clean) > 0 && clean[0].Decision != nil {
			out = append(out, *clean[0].Decision)
		}
	}
	return out, cursor, rows.Err()
}

// SanitizeTrapUpdates removes blocked locations from durable derived metadata.
// Empty updates are omitted during physical cleanup; report SQL is purged by
// its own destination step, so the outbox need not retain a blocked site name.
func SanitizeTrapUpdates(updates []TrapUpdate, match func(string) bool) ([]TrapUpdate, bool, error) {
	out := make([]TrapUpdate, 0, len(updates))
	changed := false
	for _, u := range updates {
		if u.Finding != nil {
			if findingMatches(*u.Finding, match) {
				changed = true
				continue
			}
			out = append(out, u)
			continue
		}
		if match(site.HTTPURL(u.Site)) {
			changed = true
			continue
		}
		if u.Decision == nil {
			out = append(out, u)
			continue
		}
		d := *u.Decision
		if d.Gateway != nil {
			g := *d.Gateway
			g.Representatives = nil
			location := func(raw string) string {
				if strings.Contains(raw, "://") {
					return raw
				}
				return site.HTTPURL(raw)
			}
			if g.Destination != "" && match(location(g.Destination)) {
				g.Destination = ""
				changed = true
			}
			for _, raw := range d.Gateway.Representatives {
				if match(location(raw)) {
					changed = true
				} else {
					g.Representatives = append(g.Representatives, raw)
				}
			}
			d.Gateway = &g
		}
		out = append(out, TrapUpdate{Site: u.Site, Decision: &d})
	}
	return out, changed, nil
}

func (s *Store) purgeTrapDecisions(ctx context.Context, match func(string) bool) error {
	if err := s.purgeTrapFindings(ctx, match, true); err != nil {
		return err
	}
	after := ""
	for {
		rows, err := s.db.QueryContext(ctx, `SELECT site FROM trap_decisions WHERE site>? ORDER BY site LIMIT 128`, after)
		if err != nil {
			return err
		}
		var keys []string
		for rows.Next() {
			var key string
			if err = rows.Scan(&key); err != nil {
				rows.Close()
				return err
			}
			keys = append(keys, key)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if len(keys) == 0 {
			return nil
		}
		err = s.batch(ctx, func(tx *sql.Tx) error {
			for _, key := range keys {
				var raw []byte
				err := tx.QueryRowContext(ctx, `SELECT payload FROM trap_decisions WHERE site=?`, key).Scan(&raw)
				if err == sql.ErrNoRows {
					continue
				}
				if err != nil {
					return err
				}
				var d trap.Decision
				if err = json.Unmarshal(raw, &d); err != nil {
					return err
				}
				clean, changed, err := SanitizeTrapUpdates([]TrapUpdate{{Site: key, Decision: &d}}, match)
				if err != nil {
					return err
				}
				if !changed {
					continue
				}
				if len(clean) == 0 {
					clean = []TrapUpdate{{Site: key}}
				}
				if err = applyTrapUpdatesTx(ctx, tx, clean); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		after = keys[len(keys)-1]
		protection.CleanupScanned(ctx, int64(len(keys)))
	}
}

func (s *Store) verifyTrapDecisions(ctx context.Context, match func(string) bool) error {
	if err := s.purgeTrapFindings(ctx, match, false); err != nil {
		return err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT site,payload FROM trap_decisions`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var raw []byte
		if err = rows.Scan(&key, &raw); err != nil {
			return err
		}
		var d trap.Decision
		if err = json.Unmarshal(raw, &d); err != nil {
			return err
		}
		_, changed, err := SanitizeTrapUpdates([]TrapUpdate{{Site: key, Decision: &d}}, match)
		if err != nil {
			return err
		}
		if changed {
			return errors.New("matching trap metadata remains")
		}
	}
	return rows.Err()
}

// PrepareTrapUpdates shares metadata validation/redaction with authoritative
// native owners, so a blocked nested location never enters their outbox.
func PrepareTrapUpdates(policy *protection.Policy, updates []TrapUpdate) ([]TrapUpdate, []string, error) {
	return filterTrapUpdates(policy, updates)
}
