package originfrontier

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/cockroachdb/pebble/v2"
)

func spineFormatVersion(raw []byte) (int, bool) {
	const prefix = "resident-spine-"
	text := string(raw)
	if !strings.HasPrefix(text, prefix) {
		return 0, false
	}
	version, err := strconv.Atoi(strings.TrimPrefix(text, prefix))
	return version, err == nil && version >= 2 && version <= 31 && text == prefix+strconv.Itoa(version)
}

// Grouped owner preparations must see a format fence staged by an earlier
// member, just as they see its evidence. The fence becomes visible to ordinary
// readers only with the shared synchronous commit.
func (s *SpineStore) requirePreparedFormat(view *spineView, batch *pebble.Batch, minimum int) error {
	if err := s.requireFormat(batch, minimum); err != nil {
		return err
	}
	raw, err := s.preparedURLValue(view, []byte("format"))
	if err != nil {
		return err
	}
	var current int
	if _, err := fmt.Sscanf(string(raw), "resident-spine-%d", &current); err != nil {
		return err
	}
	reader := batch.Reader()
	for {
		_, key, value, ok, err := reader.Next()
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		if string(key) == "format" {
			var staged int
			if _, err := fmt.Sscanf(string(value), "resident-spine-%d", &staged); err != nil {
				return err
			}
			current = max(current, staged)
		}
	}
	return preparedURLSet(view, batch, []byte("format"), []byte(fmt.Sprintf("resident-spine-%d", max(current, minimum))))
}

// Called only by the existing shard owner. A later ordinary effect must never
// downgrade a format fence installed by retirement or another committed feature.
func (s *SpineStore) requireFormat(batch *pebble.Batch, minimum int) error {
	raw, closer, err := s.readGet([]byte("format"))
	if err != nil {
		return err
	}
	defer closer.Close()
	var current int
	if _, err = fmt.Sscanf(string(raw), "resident-spine-%d", &current); err != nil {
		return err
	}
	// Composite owner mutations may prepare several effects in this batch.
	// Preserve an earlier, stronger fence before the batch becomes committed.
	reader := batch.Reader()
	for {
		_, key, value, ok, err := reader.Next()
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		if string(key) == "format" {
			var prepared int
			if _, err := fmt.Sscanf(string(value), "resident-spine-%d", &prepared); err != nil {
				return err
			}
			current = max(current, prepared)
		}
	}
	if current >= minimum {
		return nil
	}
	return batch.Set([]byte("format"), []byte(fmt.Sprintf("resident-spine-%d", minimum)), nil)
}

// Independent preparation batches can request different minimum formats. Keep
// the strongest fence when combining them, regardless of preparation order.
func applySpineBatch(dst, src *pebble.Batch) error {
	minimum := 0
	for _, batch := range []*pebble.Batch{dst, src} {
		reader := batch.Reader()
		for {
			_, key, value, ok, err := reader.Next()
			if err != nil {
				return err
			}
			if !ok {
				break
			}
			if string(key) == "format" {
				var format int
				if _, err := fmt.Sscanf(string(value), "resident-spine-%d", &format); err != nil {
					return err
				}
				minimum = max(minimum, format)
			}
		}
	}
	if err := dst.Apply(src, nil); err != nil {
		return err
	}
	if minimum != 0 {
		return dst.Set([]byte("format"), []byte(fmt.Sprintf("resident-spine-%d", minimum)), nil)
	}
	return nil
}
