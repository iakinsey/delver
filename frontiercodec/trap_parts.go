package frontiercodec

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"sort"

	"github.com/iakinsey/delver/trap"
)

// Typed evidence avoids reconstructing and reparsing a full decimal JSON
// family for every observation. Generic JSON load/export remains available.
func packFamilyNumbers(values []uint64) []byte {
	out := make([]byte, len(values)*8)
	for i, n := range values {
		binary.LittleEndian.PutUint64(out[i*8:], n)
	}
	return out
}
func unpackFamilyNumbers(raw []byte) ([]uint64, error) {
	if len(raw)%8 != 0 {
		return nil, errors.New("invalid packed family fingerprint length")
	}
	out := make([]uint64, len(raw)/8)
	for i := range out {
		out[i] = binary.LittleEndian.Uint64(raw[i*8:])
	}
	return out, nil
}

func prepareTrapParts(f trap.Family) (familyHeader, map[string][]byte, error) {
	h := familyHeader{Fields: map[string]familyField{}}
	parts := map[string][]byte{}
	total := 0
	add := func(raw []byte, name string) familyReference {
		total += len(raw)
		hash := familyHash(raw)
		parts[hash] = raw
		return familyReference{Hash: hash, Name: name}
	}
	value := func(name string, v interface{}) error {
		raw, err := json.Marshal(v)
		if err != nil {
			return err
		}
		h.Fields[name] = familyField{Kind: "value", Parts: []familyReference{add(raw, "")}}
		return nil
	}
	for name, values := range map[string][]uint64{"signature": f.Signature, "urls": f.URLs, "patterns": f.Patterns} {
		if len(values) > 128<<20/8 {
			return h, nil, errors.New("family fingerprint exceeds decoding bound")
		}
		if values == nil {
			if err := value(name, nil); err != nil {
				return h, nil, err
			}
			continue
		}
		h.Fields[name] = familyField{Kind: "uint64", Parts: []familyReference{add(packFamilyNumbers(values), "")}}
	}
	if err := value("id", f.ID); err != nil {
		return h, nil, err
	}
	if err := value("destinations", f.Destinations); err != nil {
		return h, nil, err
	}
	if f.SitePatterns == nil {
		if err := value("site_patterns", nil); err != nil {
			return h, nil, err
		}
	} else {
		field := familyField{Kind: "uint64_map"}
		var names []string
		for name := range f.SitePatterns {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			values := f.SitePatterns[name]
			if len(values) > 128<<20/8 {
				return h, nil, errors.New("site fingerprint exceeds decoding bound")
			}
			// A leading byte preserves nil versus an empty fingerprint vector.
			raw := []byte{0}
			if values != nil {
				raw = append([]byte{1}, packFamilyNumbers(values)...)
			}
			field.Parts = append(field.Parts, add(raw, name))
		}
		h.Fields["site_patterns"] = field
	}
	if f.Observations == nil {
		if err := value("observations", nil); err != nil {
			return h, nil, err
		}
	} else {
		field := familyField{Kind: "array"}
		for _, o := range f.Observations {
			raw, err := json.Marshal(o)
			if err != nil {
				return h, nil, err
			}
			field.Parts = append(field.Parts, add(raw, ""))
		}
		h.Fields["observations"] = field
	}
	if total > 128<<20 {
		return h, nil, errors.New("family exceeds existing decoding bound")
	}
	raw, err := json.Marshal(h.Fields)
	if err != nil {
		return h, nil, err
	}
	h.Digest = familyHash(raw)
	return h, parts, nil
}

func unpackSiteNumbers(raw []byte) ([]uint64, error) {
	if len(raw) == 1 && raw[0] == 0 {
		return nil, nil
	}
	if len(raw) == 0 || raw[0] != 1 {
		return nil, errors.New("invalid packed site fingerprint")
	}
	return unpackFamilyNumbers(raw[1:])
}

func (s FamilyParts) ApplyTrap(ctx context.Context, key string, f trap.Family, expected, operation string) (string, error) {
	header, parts, err := prepareTrapParts(f)
	if err != nil {
		return "", err
	}
	return s.applyPrepared(ctx, key, header, parts, expected, operation)
}

func (s FamilyParts) LoadTrap(ctx context.Context, key string) (f trap.Family, digest string, err error) {
	prefix := familyPrefix(key)
	h, err := s.header(ctx, prefix)
	if err != nil {
		return f, "", err
	}
	if h.TrapLog != nil {
		f, err := s.loadTrapLog(ctx, key, h)
		return f, h.Digest, err
	}
	return s.loadTrapFields(ctx, prefix, h, nil)
}

// A selected site loads its own novelty vector. Other site names are retained
// for the unchanged window-pruning algorithm, without reading their vectors.
func (s FamilyParts) loadTrapFields(ctx context.Context, prefix string, h familyHeader, selectedSite *string) (f trap.Family, digest string, err error) {
	for name, field := range h.Fields {
		var target interface{}
		switch name {
		case "id":
			target = &f.ID
		case "signature":
			target = &f.Signature
		case "urls":
			target = &f.URLs
		case "patterns":
			target = &f.Patterns
		case "destinations":
			target = &f.Destinations
		case "observations":
			target = &f.Observations
		case "site_patterns":
			target = &f.SitePatterns
		default:
			return f, "", errors.New("unsupported trap evidence field")
		}
		if field.Kind == "array" {
			if name != "observations" {
				return f, "", errors.New("unexpected trap evidence array")
			}
			f.Observations = make([]trap.Measurement, 0, len(field.Parts))
		} else if field.Kind == "map" || field.Kind == "uint64_map" {
			if name != "site_patterns" {
				return f, "", errors.New("unexpected trap evidence map")
			}
			f.SitePatterns = map[string][]uint64{}
		} else if len(field.Parts) != 1 {
			return f, "", errors.New("invalid trap evidence reference")
		}
		for _, ref := range field.Parts {
			if selectedSite != nil && name == "site_patterns" && (field.Kind == "map" || field.Kind == "uint64_map") && ref.Name != *selectedSite {
				f.SitePatterns[ref.Name] = nil
				continue
			}
			raw, e := s.Engine.Get(ctx, []byte(prefix+"part/"+ref.Hash))
			if e != nil {
				return f, "", e
			}
			if familyHash(raw) != ref.Hash {
				return f, "", errors.New("family part checksum mismatch")
			}
			switch field.Kind {
			case "value":
				err = json.Unmarshal(raw, target)
			case "uint64":
				p, ok := target.(*[]uint64)
				if !ok {
					return f, "", errors.New("unexpected fingerprint field")
				}
				*p, err = unpackFamilyNumbers(raw)
			case "uint64_map":
				f.SitePatterns[ref.Name], err = unpackSiteNumbers(raw)
			case "map":
				var values []uint64
				err = json.Unmarshal(raw, &values)
				f.SitePatterns[ref.Name] = values
			case "array":
				var o trap.Measurement
				err = json.Unmarshal(raw, &o)
				f.Observations = append(f.Observations, o)
			default:
				return f, "", errors.New("unsupported trap evidence encoding")
			}
			if err != nil {
				return f, "", err
			}
		}
	}
	return f, h.Digest, nil
}
