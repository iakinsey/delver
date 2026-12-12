package report

import (
	"context"
	"database/sql"
	"encoding/json"
	"github.com/iakinsey/delver/site"
	"net"
	"strings"

	"github.com/iakinsey/delver/protection"
	"github.com/mattn/go-sqlite3"
)

// Each reader owns its SQL predicates and policy snapshot. Filtering happens
// before LIMIT, so a blocked newest prefix cannot hide older eligible records.
// The final digest fence rejects results assembled across policy activation.
type protectedReader struct {
	*sql.Conn
	store   *Store
	digest  string
	visible func(string) bool
}

func (s *Store) protectedReader(ctx context.Context) (*protectedReader, error) {
	digest, match, err := s.policy.DestinationPayloadFilter()
	if err != nil {
		return nil, err
	}
	hostDigest, blockedHost := s.policy.DestinationHostFilter()
	if hostDigest != digest {
		return nil, protection.ErrChanged
	}
	r := &protectedReader{store: s, digest: digest}
	r.visible = func(payload string) bool {
		if !json.Valid([]byte(payload)) {
			return false
		}
		// A saved record's exact hostname is identity, not its root URL. A
		// URL-only block of / must not suppress /allowed on the same host.
		var record SavedRecord
		if err := json.Unmarshal([]byte(payload), &record); err != nil {
			return false
		}
		if record.URI != "" {
			record.Host = ""
			encoded, err := json.Marshal(record)
			if err != nil {
				return false
			}
			payload = string(encoded)
		}
		_, changed, err := protection.SanitizeJSON([]byte(payload), match)
		return err == nil && !changed
	}
	r.Conn, err = s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	err = r.Raw(func(driver interface{}) error {
		c := driver.(*sqlite3.SQLiteConn)
		if err := c.RegisterFunc("report_visible_payload", r.visible, true); err != nil {
			return err
		}
		if err := c.RegisterFunc("report_visible_uri", func(raw string) bool {
			normal, _, err := Normalize(raw)
			return err == nil && !match(normal)
		}, true); err != nil {
			return err
		}
		if err := c.RegisterFunc("report_visible_text", func(value string) bool {
			if protection.References(value, match) {
				return false
			}
			return strings.ContainsAny(value, " /\t\r\n") || !(strings.Contains(value, ".") || net.ParseIP(value) != nil) || !match(site.HTTPURL(value))
		}, true); err != nil {
			return err
		}
		return c.RegisterFunc("report_visible_host", func(host string) bool { return blockedHost == nil || !blockedHost(host) }, false)
	})
	if err != nil {
		r.Conn.Close()
		return nil, err
	}
	return r, nil
}
func (r *protectedReader) Close() error {
	// Drop closures before returning the connection to the shared pool.
	_ = r.Raw(func(driver interface{}) error {
		c := driver.(*sqlite3.SQLiteConn)
		if err := c.RegisterFunc("report_visible_payload", func(string) bool { return false }, true); err != nil {
			return err
		}
		for _, name := range []string{"report_visible_uri", "report_visible_text"} {
			if err := c.RegisterFunc(name, func(string) bool { return false }, true); err != nil {
				return err
			}
		}
		return c.RegisterFunc("report_visible_host", func(string) bool { return false }, false)
	})
	return r.Conn.Close()
}
func (r *protectedReader) fence() error {
	return r.store.policy.GuardDestinationDigest(r.digest, func() error { return nil })
}

const visibleHostConnections = `(SELECT COUNT(*) FROM (
 SELECT target AS peer FROM edges WHERE source=h.id
 UNION SELECT source FROM edges WHERE target=h.id
) JOIN hosts neighbor ON neighbor.id=peer WHERE report_visible_host(neighbor.name))`
