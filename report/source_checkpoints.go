package report

import (
	"context"
	"errors"
	"strings"
)

// ReportSourceCheckpoints reads bounded indexed progress keys in one statement. The
// existing individual-source method remains unchanged for other callers.
func (s *Store) ReportSourceCheckpoints(ctx context.Context, sources []string) (map[string]int64, error) {
	if len(sources) < 1 || len(sources) > 8 {
		return nil, errors.New("bounded sources required")
	}
	positions := make(map[string]int64, len(sources))
	keys := make(map[string]string, len(sources))
	args := make([]interface{}, 0, len(sources))
	for _, source := range sources {
		if !validRepeatedSource(source) {
			return nil, errors.New("stable report source required")
		}
		if _, ok := positions[source]; ok {
			return nil, errors.New("duplicate report source")
		}
		positions[source] = 0
		key := "native-report/" + source
		keys[key] = source
		args = append(args, key)
	}
	rows, err := s.db.QueryContext(ctx, "SELECT key,value FROM progress WHERE key IN("+strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var value int64
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		source, ok := keys[key]
		if !ok || value < 0 {
			return nil, errors.New("invalid report progress")
		}
		positions[source] = value
	}
	return positions, rows.Err()
}
