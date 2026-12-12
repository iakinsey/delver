package frontier

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"strings"

	"github.com/dgraph-io/badger/v3"
	"github.com/golang/snappy"
)

// Only the internal representation changes. The public record, observation
// windows and every fingerprint bit retain their existing meaning.
type compactTrapFamily struct {
	ID           string            `json:"id"`
	Signature    []byte            `json:"signature"`
	URLs         []byte            `json:"urls"`
	Patterns     []byte            `json:"patterns"`
	SitePatterns map[string][]byte `json:"site_patterns"`
	Destinations []string          `json:"destinations"`
	Observations []TrapMeasurement `json:"observations"`
}

var errCompactTrapLimit = errors.New("trap family exceeds compact encoding limit")

func trapNumbers(values []uint64) []byte {
	if values == nil {
		return nil
	}
	raw := make([]byte, 8*len(values))
	for n, v := range values {
		binary.LittleEndian.PutUint64(raw[n*8:], v)
	}
	return raw
}

func trapValues(raw []byte) ([]uint64, error) {
	if raw == nil {
		return nil, nil
	}
	if len(raw)%8 != 0 {
		return nil, fmt.Errorf("invalid trap fingerprint length")
	}
	values := make([]uint64, len(raw)/8)
	for n := range values {
		values[n] = binary.LittleEndian.Uint64(raw[n*8:])
	}
	return values, nil
}

func encodeCompactTrapFamily(f TrapFamily) ([]byte, error) {
	c := compactTrapFamily{ID: f.ID, Signature: trapNumbers(f.Signature), URLs: trapNumbers(f.URLs), Patterns: trapNumbers(f.Patterns), Destinations: f.Destinations, Observations: f.Observations}
	if f.SitePatterns != nil {
		c.SitePatterns = make(map[string][]byte, len(f.SitePatterns))
		for site, values := range f.SitePatterns {
			c.SitePatterns[site] = trapNumbers(values)
		}
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	if len(raw) > maxFamilyDecoded {
		return nil, errCompactTrapLimit
	}
	out := make([]byte, 12+snappy.MaxEncodedLen(len(raw)))
	copy(out, []byte{0xd7, 'D', 'F', 3})
	binary.BigEndian.PutUint32(out[4:8], uint32(len(raw)))
	binary.BigEndian.PutUint32(out[8:12], crc32.ChecksumIEEE(raw))
	encoded := snappy.Encode(out[12:], raw)
	return out[:12+len(encoded)], nil
}

func compactTrapEncoding(raw []byte) bool {
	return len(raw) >= 4 && bytes.Equal(raw[:4], []byte{0xd7, 'D', 'F', 3})
}

func decodeCompactTrapFamily(raw []byte) (f TrapFamily, err error) {
	plain, err := compactTrapPayload(raw)
	if err != nil {
		return f, err
	}
	var c compactTrapFamily
	decoder := json.NewDecoder(bytes.NewReader(plain))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&c); err != nil {
		return f, err
	}
	var extra interface{}
	if err := decoder.Decode(&extra); err != io.EOF {
		return f, fmt.Errorf("unexpected compact trap trailing data")
	}
	f.ID, f.Destinations, f.Observations = c.ID, c.Destinations, c.Observations
	if f.Signature, err = trapValues(c.Signature); err != nil {
		return f, err
	}
	if f.URLs, err = trapValues(c.URLs); err != nil {
		return f, err
	}
	if f.Patterns, err = trapValues(c.Patterns); err != nil {
		return f, err
	}
	if c.SitePatterns != nil {
		f.SitePatterns = make(map[string][]uint64, len(c.SitePatterns))
		for site, raw := range c.SitePatterns {
			values, e := trapValues(raw)
			if e != nil {
				return f, e
			}
			f.SitePatterns[site] = values
		}
	}
	return f, nil
}

func compactTrapPayload(raw []byte) ([]byte, error) {
	if len(raw) < 12 || !compactTrapEncoding(raw) {
		return nil, fmt.Errorf("unsupported compact trap encoding")
	}
	n, err := snappy.DecodedLen(raw[12:])
	if err != nil {
		return nil, err
	}
	if n > maxFamilyDecoded || n != int(binary.BigEndian.Uint32(raw[4:8])) {
		return nil, fmt.Errorf("invalid compact trap expansion")
	}
	plain, err := snappy.Decode(nil, raw[12:])
	if err != nil {
		return nil, err
	}
	if crc32.ChecksumIEEE(plain) != binary.BigEndian.Uint32(raw[8:12]) {
		return nil, fmt.Errorf("compact trap checksum mismatch")
	}
	return plain, nil
}

type trapFamilyHeader struct {
	ID        string   `json:"id"`
	Signature []uint64 `json:"signature"`
}

func readTrapFamilyHeader(tx *badger.Txn, key string, header *trapFamilyHeader) error {
	item, err := tx.Get([]byte(key))
	if err != nil {
		return err
	}
	return item.Value(func(raw []byte) error {
		if !compactTrapEncoding(raw) {
			plain, err := decodeStored(key, raw)
			if err != nil {
				return err
			}
			return json.Unmarshal(plain, header)
		}
		plain, err := compactTrapPayload(raw)
		if err != nil {
			return err
		}
		var compact struct {
			ID        string `json:"id"`
			Signature []byte `json:"signature"`
		}
		if err := json.Unmarshal(plain, &compact); err != nil {
			return err
		}
		header.ID = compact.ID
		header.Signature, err = trapValues(compact.Signature)
		return err
	})
}

func (s *Store) writeTrapFamily(tx *badger.Txn, key string, f TrapFamily) error {
	compact := s.evidenceOwnerEnabled.Load()
	if !compact && s.originCatalogSelected.Load() {
		state, err := readOriginCatalogMigration(tx)
		if err != nil {
			return err
		}
		compact = state.Phase == "ready"
	}
	if !compact {
		// Metadata-only evidence owners intentionally omit URL-catalog state.
		// Preserve the captured encoding rather than expanding packed hashes
		// back into decimal JSON on the first observation after cloning.
		if previous, err := tx.Get([]byte(key)); err == nil {
			if err := previous.Value(func(raw []byte) error {
				compact = compactTrapEncoding(raw)
				return nil
			}); err != nil {
				return err
			}
		} else if err != badger.ErrKeyNotFound {
			return err
		}
	}
	if !compact {
		return write(tx, key, f)
	}
	if !strings.HasPrefix(key, "trap/family/") {
		return fmt.Errorf("invalid compact trap destination")
	}
	raw, err := encodeCompactTrapFamily(f)
	if errors.Is(err, errCompactTrapLimit) {
		return write(tx, key, f)
	}
	if err != nil {
		return err
	}
	if old, err := tx.Get([]byte(key)); err == nil {
		same := false
		if err := old.Value(func(previous []byte) error { same = bytes.Equal(previous, raw); return nil }); err != nil {
			return err
		}
		if same {
			return nil
		}
	} else if err != badger.ErrKeyNotFound {
		return err
	}
	return tx.Set([]byte(key), raw)
}
