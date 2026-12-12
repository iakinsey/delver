package frontiercodec

// This prototype changes evidence storage, not classification. Immutable parts
// retain every supplied fingerprint, window position and measurement. Publishing
// the small header and replay receipt is the only visibility boundary.
import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/repetition"
	"sort"
	"strings"
)

type FamilyParts struct{ Engine Engine }
type familyReference struct {
	Hash string `json:"hash"`
	Name string `json:"name,omitempty"`
}
type familyField struct {
	Kind  string            `json:"kind"`
	Parts []familyReference `json:"parts"`
}
type familyHeader struct {
	TrapLog *trapLogHeader         `json:"trap_log,omitempty"`
	Frame   bool                   `json:"repeated_frame,omitempty"`
	Fields  map[string]familyField `json:"fields"`
	Digest  string                 `json:"digest"`
}
type familyGarbage struct {
	Parts        []string `json:"parts"`
	Offset       int      `json:"offset"`
	RecordPrefix string   `json:"record_prefix,omitempty"`
}

func familyHash(raw []byte) string   { v := sha256.Sum256(raw); return hex.EncodeToString(v[:]) }
func familyPrefix(key string) string { return "family/" + familyHash([]byte(key)) + "/" }
func familyDirectoryKey(key string) []byte {
	return []byte("native/family-directory/" + familyHash([]byte(key)))
}

func splitFamily(raw []byte) (familyHeader, map[string][]byte, error) {
	var fields map[string]json.RawMessage
	if len(raw) > 128<<20 {
		return familyHeader{}, nil, errors.New("family exceeds existing 128 MiB decoding bound")
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return familyHeader{}, nil, err
	}
	if fields == nil {
		return familyHeader{}, nil, errors.New("family must be an object")
	}
	h := familyHeader{Fields: map[string]familyField{}}
	parts := map[string][]byte{}
	add := func(raw []byte, name string) familyReference {
		hash := familyHash(raw)
		parts[hash] = raw
		return familyReference{Hash: hash, Name: name}
	}
	for name, body := range fields {
		field := familyField{Kind: "value"}
		switch {
		case name == "site_patterns" && len(body) > 0 && body[0] == '{':
			field.Kind = "map"
			var values map[string]json.RawMessage
			if err := json.Unmarshal(body, &values); err != nil {
				return h, nil, err
			}
			names := make([]string, 0, len(values))
			for key := range values {
				names = append(names, key)
			}
			sort.Strings(names)
			for _, key := range names {
				field.Parts = append(field.Parts, add(values[key], key))
			}
		case (name == "observations" || name == "evidence") && len(body) > 0 && body[0] == '[':
			field.Kind = "array"
			var values []json.RawMessage
			if err := json.Unmarshal(body, &values); err != nil {
				return h, nil, err
			}
			for _, value := range values {
				field.Parts = append(field.Parts, add(value, ""))
			}
		default:
			field.Parts = []familyReference{add(body, "")}
		}
		h.Fields[name] = field
	}
	canonical, err := json.Marshal(h.Fields)
	if err != nil {
		return h, nil, err
	}
	h.Digest = familyHash(canonical)
	return h, parts, nil
}

func (s FamilyParts) header(ctx context.Context, prefix string) (familyHeader, error) {
	var h familyHeader
	raw, err := s.Engine.Get(ctx, []byte(prefix+"head"))
	if err != nil {
		return h, err
	}
	err = json.Unmarshal(raw, &h)
	return h, err
}

// Apply requires the caller's individual physical-shard ownership lock. Missing
// parts after interruption are safe to replay; an unpublished generation cannot
// replace visible evidence. No family-wide/URL-wide mutex is introduced here.
func (s FamilyParts) Apply(ctx context.Context, key string, raw []byte, expected, operation string) (string, error) {
	next, parts, err := splitFamily(raw)
	if err != nil {
		return "", err
	}
	return s.applyPrepared(ctx, key, next, parts, expected, operation)
}

func (s FamilyParts) applyPrepared(ctx context.Context, key string, next familyHeader, parts map[string][]byte, expected, operation string) (string, error) {
	return s.applyPreparedMode(ctx, key, next, parts, expected, operation, false)
}
func (s FamilyParts) applyPreparedMode(ctx context.Context, key string, next familyHeader, parts map[string][]byte, expected, operation string, forceLegacy bool) (string, error) {
	if operation == "" {
		return "", errors.New("stable family operation identity required")
	}
	prefix := familyPrefix(key)
	receipt := []byte(prefix + "receipt/" + familyHash([]byte(operation)))
	if previous, e := s.Engine.Get(ctx, receipt); e == nil {
		if string(previous) != next.Digest {
			return "", errors.New("family replay payload changed")
		}
		return next.Digest, nil
	} else if !errors.Is(e, ErrNotFound) {
		return "", e
	}
	old, err := s.header(ctx, prefix)
	if errors.Is(err, ErrNotFound) {
		old = familyHeader{Fields: map[string]familyField{}}
	} else if err != nil {
		return "", err
	}
	if old.TrapLog != nil {
		return "", errors.New("compact trap events require explicit reverse projection before generic rewrite")
	}
	if old.Frame && !forceLegacy {
		// Generic administrative JSON rewrites preserve the active representation.
		fields := map[string]json.RawMessage{}
		for name, field := range next.Fields {
			switch field.Kind {
			case "value":
				if len(field.Parts) != 1 {
					return "", errors.New("invalid framed replacement")
				}
				fields[name] = parts[field.Parts[0].Hash]
			case "array":
				values := []json.RawMessage{}
				for _, ref := range field.Parts {
					values = append(values, parts[ref.Hash])
				}
				encoded, e := json.Marshal(values)
				if e != nil {
					return "", e
				}
				fields[name] = encoded
			default:
				return "", errors.New("unsupported framed replacement field")
			}
		}
		raw, err := json.Marshal(fields)
		if err != nil {
			return "", err
		}
		var f repetition.FamilyState
		if err = json.Unmarshal(raw, &f); err != nil {
			return "", err
		}
		return (repeatedFramesStore{s.Engine}).Apply(ctx, key, f, expected, operation)
	}
	if old.Digest != expected {
		return "", errors.New("family predecessor changed")
	}
	// The predecessor's immutable parts were published atomically with its
	// header. Unchanged references need no point lookup on every observation;
	// loading evidence still verifies each part's checksum. New references and
	// parts left by an interrupted preparation retain the ordinary read/check.
	published := map[string]bool{}
	for _, field := range old.Fields {
		for _, ref := range field.Parts {
			published[ref.Hash] = true
		}
	}
	var staged []Mutation
	used := map[string]bool{}
	for _, field := range next.Fields {
		for _, ref := range field.Parts {
			used[ref.Hash] = true
		}
	}
	hashes := make([]string, 0, len(used))
	for hash := range used {
		hashes = append(hashes, hash)
	}
	sort.Strings(hashes)
	for _, hash := range hashes {
		if published[hash] {
			continue
		}
		key := []byte(prefix + "part/" + hash)
		if value, e := s.Engine.Get(ctx, key); e == nil {
			if familyHash(value) != hash {
				return "", errors.New("family part checksum mismatch")
			}
			continue
		} else if !errors.Is(e, ErrNotFound) {
			return "", e
		}
		value, present := parts[hash]
		if !present || familyHash(value) != hash {
			return "", errors.New("missing or invalid prepared family part")
		}
		staged = append(staged, Mutation{Record: Record{Key: key, Value: value}})
	}
	obsolete := map[string]bool{}
	for _, field := range old.Fields {
		for _, ref := range field.Parts {
			if !used[ref.Hash] {
				obsolete[ref.Hash] = true
			}
		}
	}
	header, err := json.Marshal(next)
	if err != nil {
		return "", err
	}
	commit := []Mutation{{Record: Record{Key: []byte(prefix + "head"), Value: header}}, {Record: Record{Key: receipt, Value: []byte(next.Digest)}}}
	if len(obsolete) > 0 {
		garbage := familyGarbage{}
		for hash := range obsolete {
			garbage.Parts = append(garbage.Parts, hash)
		}
		sort.Strings(garbage.Parts)
		if len(staged)+len(commit)+len(garbage.Parts) <= 128 {
			// The ordinary bounded-window update retires evicted parts in the
			// same durable transaction. MVCC readers retain their old version;
			// creating a separate one-part GC job per page would add syncs and
			// maintenance debt proportional to fetch throughput.
			for _, hash := range garbage.Parts {
				commit = append(commit, Mutation{Record: Record{Key: []byte(prefix + "part/" + hash)}, Delete: true})
			}
		} else {
			body, err := json.Marshal(garbage)
			if err != nil {
				return "", err
			}
			commit = append(commit, Mutation{Record: Record{Key: []byte(prefix + "gc/" + familyHash([]byte(operation))), Value: body}})
		}
	}
	if len(staged)+len(commit) <= 128 {
		// Ordinary observations publish their changed parts and header together:
		// no extra sync/transaction is added to the steady-state write path.
		commit = append(staged, commit...)
	} else {
		// Large initial imports leave a bounded, collectable preparation record.
		// A crash cannot expose a header referring to unfinished parts.
		prepareKey := []byte(prefix + "gc/prepare-" + familyHash([]byte(operation)))
		garbage, _ := json.Marshal(familyGarbage{Parts: hashes})
		if err = s.Engine.Commit(ctx, []Mutation{{Record: Record{Key: prepareKey, Value: garbage}}}); err != nil {
			return "", err
		}
		for len(staged) > 0 {
			n := len(staged)
			if n > 128 {
				n = 128
			}
			if err = s.Engine.Commit(ctx, staged[:n]); err != nil {
				return "", err
			}
			staged = staged[n:]
		}
		commit = append(commit, Mutation{Record: Record{Key: prepareKey}, Delete: true})
	}
	if err = s.Engine.Commit(ctx, commit); err != nil {
		return "", err
	}
	return next.Digest, nil
}

func (s FamilyParts) Load(ctx context.Context, key string) ([]byte, string, error) {
	prefix := familyPrefix(key)
	h, err := s.header(ctx, prefix)
	if err != nil {
		return nil, "", err
	}
	if h.TrapLog != nil {
		f, err := s.loadTrapLog(ctx, key, h)
		if err != nil {
			return nil, "", err
		}
		raw, err := json.Marshal(f)
		return raw, h.Digest, err
	}
	if h.Frame {
		f, digest, err := (repeatedFramesStore{s.Engine}).Load(ctx, key)
		if err != nil {
			return nil, "", err
		}
		raw, err := json.Marshal(f)
		return raw, digest, err
	}
	return s.loadFields(ctx, prefix, h)
}

// Structural lookup reads identity/signature without decoding unrelated windows.
func (s FamilyParts) LoadFields(ctx context.Context, key string, names ...string) ([]byte, string, error) {
	if len(names) == 0 || len(names) > 32 {
		return nil, "", errors.New("bounded field selection required")
	}
	prefix := familyPrefix(key)
	h, err := s.header(ctx, prefix)
	if err != nil {
		return nil, "", err
	}
	if h.TrapLog != nil {
		selected := map[string]interface{}{}
		full := false
		for _, name := range names {
			switch name {
			case "id":
				selected[name] = h.TrapLog.ID
			case "signature":
				selected[name] = h.TrapLog.Signature
			default:
				full = true
			}
		}
		if full {
			f, err := s.loadTrapLog(ctx, key, h)
			if err != nil {
				return nil, "", err
			}
			raw, err := json.Marshal(f)
			if err != nil {
				return nil, "", err
			}
			var fields map[string]json.RawMessage
			if err = json.Unmarshal(raw, &fields); err != nil {
				return nil, "", err
			}
			for _, name := range names {
				if v, ok := fields[name]; ok {
					selected[name] = v
				}
			}
		}
		raw, err := json.Marshal(selected)
		return raw, h.Digest, err
	}
	if h.Frame {
		f, digest, err := (repeatedFramesStore{s.Engine}).Load(ctx, key)
		if err != nil {
			return nil, "", err
		}
		raw, err := json.Marshal(f)
		if err != nil {
			return nil, "", err
		}
		var fields map[string]json.RawMessage
		if err = json.Unmarshal(raw, &fields); err != nil {
			return nil, "", err
		}
		selected := map[string]json.RawMessage{}
		for _, name := range names {
			if v, ok := fields[name]; ok {
				selected[name] = v
			}
		}
		raw, err = json.Marshal(selected)
		return raw, digest, err
	}
	selected := map[string]familyField{}
	for _, name := range names {
		if field, ok := h.Fields[name]; ok {
			selected[name] = field
		}
	}
	h.Fields = selected
	return s.loadFields(ctx, prefix, h)
}

func (s FamilyParts) loadFields(ctx context.Context, prefix string, h familyHeader) ([]byte, string, error) {
	var err error
	fields := map[string]json.RawMessage{}
	for name, field := range h.Fields {
		values := []json.RawMessage{}
		mapped := map[string]json.RawMessage{}
		for _, ref := range field.Parts {
			value, err := s.Engine.Get(ctx, []byte(prefix+"part/"+ref.Hash))
			if err != nil {
				return nil, "", err
			}
			if familyHash(value) != ref.Hash {
				return nil, "", errors.New("family part checksum mismatch")
			}
			if field.Kind == "map" || field.Kind == "uint64_map" {
				mapped[ref.Name] = value
			} else {
				values = append(values, value)
			}
		}
		switch field.Kind {
		case "uint64":
			if len(values) != 1 {
				return nil, "", errors.New("invalid packed fingerprint reference")
			}
			decoded, e := unpackFamilyNumbers(values[0])
			if e != nil {
				return nil, "", e
			}
			fields[name], err = json.Marshal(decoded)
		case "uint64_map":
			decoded := map[string][]uint64{}
			for key, value := range mapped {
				numbers, e := unpackSiteNumbers(value)
				if e != nil {
					return nil, "", e
				}
				decoded[key] = numbers
			}
			fields[name], err = json.Marshal(decoded)
		case "map":
			fields[name], err = json.Marshal(mapped)
		case "array":
			fields[name], err = json.Marshal(values)
		case "value":
			if len(values) != 1 {
				return nil, "", errors.New("invalid family value reference")
			}
			fields[name] = values[0]
		default:
			return nil, "", fmt.Errorf("unknown family part encoding")
		}
		if err != nil {
			return nil, "", err
		}
	}
	raw, err := json.Marshal(fields)
	return raw, h.Digest, err
}

// Collect makes one bounded GC pass; protection purge must separately remove
// the entire family namespace including receipts and unfinished parts.
func (s FamilyParts) Collect(ctx context.Context, key string) (int, error) {
	return s.collect(ctx, key, 127)
}

func (s FamilyParts) collect(ctx context.Context, key string, limit int) (int, error) {
	prefix := familyPrefix(key)
	rows, err := s.Engine.Scan(ctx, []byte(prefix+"gc/"), nil, 1)
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	h, err := s.header(ctx, prefix)
	if errors.Is(err, ErrNotFound) {
		h = familyHeader{Fields: map[string]familyField{}}
	} else if err != nil {
		return 0, err
	}
	live := map[string]bool{}
	for _, field := range h.Fields {
		for _, ref := range field.Parts {
			live[ref.Hash] = true
		}
	}
	var garbage familyGarbage
	if err = json.Unmarshal(rows[0].Value, &garbage); err != nil {
		return 0, err
	}
	if garbage.Offset < 0 || garbage.Offset > len(garbage.Parts) {
		return 0, errors.New("invalid family garbage cursor")
	}
	var changes []Mutation
	recordPrefix := "part/"
	if garbage.RecordPrefix != "" {
		if garbage.RecordPrefix != "observation/" || !strings.HasPrefix(key, "repeated/family/") || !h.Frame {
			return 0, errors.New("invalid event garbage target")
		}
		f, _, err := (repeatedFramesStore{s.Engine}).Load(ctx, key)
		if err != nil {
			return 0, err
		}
		for _, observation := range f.Evidence {
			live[observation.Event] = true
		}
		recordPrefix = garbage.RecordPrefix
	}
	visited := 0
	for garbage.Offset < len(garbage.Parts) && visited < limit {
		hash := garbage.Parts[garbage.Offset]
		garbage.Offset++
		visited++
		if !live[hash] {
			changes = append(changes, Mutation{Record: Record{Key: []byte(prefix + recordPrefix + hash)}, Delete: true})
		}
	}
	if garbage.Offset == len(garbage.Parts) {
		changes = append(changes, Mutation{Record: Record{Key: rows[0].Key}, Delete: true})
	} else {
		body, err := json.Marshal(garbage)
		if err != nil {
			return 0, err
		}
		changes = append(changes, Mutation{Record: Record{Key: rows[0].Key, Value: body}})
	}
	return visited, s.Engine.Commit(ctx, changes)
}

func familyRetiredPrefix(key string) []byte {
	return []byte("native/family-retired/" + familyHash([]byte(key)) + "/")
}
func familyRetiredKey(key, operation string) []byte {
	return append(familyRetiredPrefix(key), []byte(familyHash([]byte(operation)))...)
}

type retiredFamilyReferences struct {
	References []string `json:"references"`
	Signature  []uint64 `json:"signature,omitempty"`
}
