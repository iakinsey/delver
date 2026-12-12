package frontiercodec

// The alternate repeated-family model keeps the bounded window in one compact
// frame rather than one content-addressed row per observation plus a rewritten
// reference header. It is an isolated storage kernel, not a worker resource.
import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash/crc32"
	"math"
	"reflect"
	"sort"

	"github.com/golang/snappy"
	"github.com/iakinsey/delver/repetition"
)

const repeatedFrameLimit = 128 << 20

var repeatedFrameMagic = []byte{0xd7, 'R', 'F', 1}

type repeatedWriter struct {
	raw []byte
	err error
}

func (w *repeatedWriter) u(n uint64) { w.raw = binary.AppendUvarint(w.raw, n) }
func (w *repeatedWriter) i(n int64)  { w.raw = binary.AppendVarint(w.raw, n) }
func (w *repeatedWriter) s(s string) {
	if w.err != nil {
		return
	}
	if len(s) > repeatedFrameLimit || len(w.raw)+len(s)+10 > repeatedFrameLimit {
		w.err = errors.New("repeated frame string bound exceeded")
		return
	}
	w.u(uint64(len(s)))
	w.raw = append(w.raw, s...)
}
func (w *repeatedWriter) flag(v bool) {
	if v {
		w.u(1)
	} else {
		w.u(0)
	}
}
func (w *repeatedWriter) vector(v []uint64) {
	if w.err != nil {
		return
	}
	if len(w.raw)+len(v)*8+10 > repeatedFrameLimit {
		w.err = errors.New("repeated frame expansion bound exceeded")
		return
	}
	if v == nil {
		w.u(0)
		return
	}
	if len(v) > 4096 {
		w.err = errors.New("repeated frame fingerprint bound exceeded")
		return
	}
	w.u(uint64(len(v) + 1))
	for _, n := range v {
		w.raw = binary.LittleEndian.AppendUint64(w.raw, n)
	}
}
func (w *repeatedWriter) profile(p repetition.Profile) {
	if len(p.Structure) > 128 || len(p.Text) > 128 || len(p.Destinations) > 4096 {
		w.err = errors.New("repeated profile fingerprint bound exceeded")
		return
	}
	w.s(p.RequestedURI)
	w.s(p.URI)
	w.s(p.Site)
	w.s(p.Event)
	w.i(p.Timestamp)
	w.i(p.QueuedAt)
	w.vector(p.Structure)
	w.vector(p.Text)
	w.vector(p.Destinations)
}
func (w *repeatedWriter) family(f repetition.FamilyState) {
	w.s(f.Bucket)
	w.s(f.Representative)
	w.s(f.ID)
	w.i(int64(f.Sites))
	w.i(int64(f.SupportSites))
	w.s(f.Epoch)
	w.flag(f.Confirmed)
	w.flag(f.Exempt)
	w.i(int64(f.Observations))
	for _, v := range []float64{f.Measurements.Structure, f.Measurements.Text, f.Measurements.Destinations} {
		w.raw = binary.LittleEndian.AppendUint64(w.raw, math.Float64bits(v))
	}
	w.profile(f.Prototype)
	if f.Evidence == nil {
		w.u(0)
		return
	}
	if len(f.Evidence) > 1000 {
		w.err = errors.New("repeated frame observation bound exceeded")
		return
	}
	w.u(uint64(len(f.Evidence) + 1))
	for _, e := range f.Evidence {
		w.s(e.Site)
		w.s(e.URI)
		w.s(e.Reason)
		w.flag(e.Eligible)
		w.s(e.Event)
		w.s(e.Family)
		w.i(e.Timestamp)
		w.i(e.QueuedAt)
	}
}

type repeatedReader struct {
	raw []byte
	at  int
	err error
}

func (r *repeatedReader) take(n int) []byte {
	if r.err != nil || n < 0 || n > len(r.raw)-r.at {
		r.err = errors.New("truncated repeated frame")
		return nil
	}
	v := r.raw[r.at : r.at+n]
	r.at += n
	return v
}
func (r *repeatedReader) u() uint64 {
	if r.err != nil {
		return 0
	}
	v, n := binary.Uvarint(r.raw[r.at:])
	if n <= 0 {
		r.err = errors.New("invalid repeated frame integer")
		return 0
	}
	r.at += n
	return v
}
func (r *repeatedReader) i() int64 {
	if r.err != nil {
		return 0
	}
	v, n := binary.Varint(r.raw[r.at:])
	if n <= 0 {
		r.err = errors.New("invalid repeated frame integer")
		return 0
	}
	r.at += n
	return v
}
func (r *repeatedReader) s() string {
	n := r.u()
	if n > repeatedFrameLimit {
		r.err = errors.New("repeated frame string bound exceeded")
		return ""
	}
	return string(r.take(int(n)))
}
func (r *repeatedReader) flag() bool {
	n := r.u()
	if n > 1 {
		r.err = errors.New("invalid repeated frame flag")
	}
	return n == 1
}
func (r *repeatedReader) vector() []uint64 {
	n := r.u()
	if n == 0 {
		return nil
	}
	n--
	if n > 4096 {
		r.err = errors.New("repeated frame fingerprint bound exceeded")
		return nil
	}
	raw := r.take(int(n) * 8)
	if r.err != nil {
		return nil
	}
	out := make([]uint64, int(n))
	for i := range out {
		out[i] = binary.LittleEndian.Uint64(raw[i*8:])
	}
	return out
}
func (r *repeatedReader) profile() repetition.Profile {
	return repetition.Profile{RequestedURI: r.s(), URI: r.s(), Site: r.s(), Event: r.s(), Timestamp: r.i(), QueuedAt: r.i(), Structure: r.vector(), Text: r.vector(), Destinations: r.vector()}
}
func (r *repeatedReader) family() repetition.FamilyState {
	var f repetition.FamilyState
	f.Bucket = r.s()
	f.Representative = r.s()
	f.ID = r.s()
	f.Sites = int(r.i())
	f.SupportSites = int(r.i())
	f.Epoch = r.s()
	f.Confirmed = r.flag()
	f.Exempt = r.flag()
	f.Observations = int(r.i())
	values := []*float64{&f.Measurements.Structure, &f.Measurements.Text, &f.Measurements.Destinations}
	for _, v := range values {
		raw := r.take(8)
		if r.err != nil {
			return f
		}
		*v = math.Float64frombits(binary.LittleEndian.Uint64(raw))
	}
	f.Prototype = r.profile()
	n := r.u()
	if n == 0 {
		return f
	}
	n--
	if n > 1000 {
		r.err = errors.New("repeated frame observation bound exceeded")
		return f
	}
	f.Evidence = make([]repetition.Evidence, int(n))
	for i := range f.Evidence {
		e := &f.Evidence[i]
		e.Site = r.s()
		e.URI = r.s()
		e.Reason = r.s()
		e.Eligible = r.flag()
		e.Event = r.s()
		e.Family = r.s()
		e.Timestamp = r.i()
		e.QueuedAt = r.i()
	}
	return f
}
func encodeRepeatedFrame(f repetition.FamilyState) ([]byte, error) {
	w := repeatedWriter{}
	w.family(f)
	if w.err != nil {
		return nil, w.err
	}
	if len(w.raw) > repeatedFrameLimit {
		return nil, errors.New("repeated frame expansion bound exceeded")
	}
	encoded := snappy.Encode(nil, w.raw)
	flag := byte(1)
	if len(encoded) >= len(w.raw) {
		encoded = w.raw
		flag = 0
	}
	out := append([]byte(nil), repeatedFrameMagic...)
	out = append(out, flag)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(w.raw)))
	out = binary.LittleEndian.AppendUint32(out, crc32.ChecksumIEEE(w.raw))
	out = append(out, encoded...)
	return out, nil
}
func decodeRepeatedFrame(raw []byte) (repetition.FamilyState, error) {
	var zero repetition.FamilyState
	if len(raw) < 13 || !bytes.Equal(raw[:4], repeatedFrameMagic) {
		return zero, errors.New("unsupported repeated frame")
	}
	size := binary.LittleEndian.Uint32(raw[5:9])
	if size > repeatedFrameLimit {
		return zero, errors.New("repeated frame expansion bound exceeded")
	}
	body := raw[13:]
	switch raw[4] {
	case 0:
	case 1:
		n, err := snappy.DecodedLen(body)
		if err != nil || n != int(size) {
			return zero, errors.New("invalid repeated frame expansion")
		}
		body, err = snappy.Decode(nil, body)
		if err != nil {
			return zero, err
		}
	default:
		return zero, errors.New("unsupported repeated frame compression")
	}
	if len(body) != int(size) || crc32.ChecksumIEEE(body) != binary.LittleEndian.Uint32(raw[9:13]) {
		return zero, errors.New("repeated frame checksum mismatch")
	}
	r := repeatedReader{raw: body}
	f := r.family()
	if len(f.Prototype.Structure) > 128 || len(f.Prototype.Text) > 128 || len(f.Prototype.Destinations) > 4096 {
		return zero, errors.New("repeated profile fingerprint bound exceeded")
	}
	if r.err != nil {
		return zero, r.err
	}
	if r.at != len(body) {
		return zero, errors.New("trailing repeated frame data")
	}
	return f, nil
}

type repeatedFramesStore struct{ Engine Engine }

func (s repeatedFramesStore) Load(ctx context.Context, key string) (repetition.FamilyState, string, error) {
	raw, err := s.Engine.Get(ctx, []byte(familyPrefix(key)+"compact-repeated"))
	if err != nil {
		return repetition.FamilyState{}, "", err
	}
	f, err := decodeRepeatedFrame(raw)
	return f, familyHash(raw), err
}
func (s repeatedFramesStore) Apply(ctx context.Context, key string, f repetition.FamilyState, expected, operation string) (string, error) {
	return s.apply(ctx, key, f, expected, operation, true)
}

// The owner event receipt shares the outer transaction, so writing a second
// frame receipt would only duplicate durable history for every observation.
func (s repeatedFramesStore) applyOwner(ctx context.Context, key string, f repetition.FamilyState, expected, operation string) (string, error) {
	return s.apply(ctx, key, f, expected, operation, false)
}

func (s repeatedFramesStore) apply(ctx context.Context, key string, f repetition.FamilyState, expected, operation string, frameReceipt bool) (string, error) {
	if operation == "" {
		return "", errors.New("repeated frame operation required")
	}
	raw, err := encodeRepeatedFrame(f)
	if err != nil {
		return "", err
	}
	digest := familyHash(raw)
	prefix := familyPrefix(key)
	receipt := []byte(prefix + "compact-receipt/" + familyHash([]byte(operation)))
	if frameReceipt {
		old, err := s.Engine.Get(ctx, receipt)
		if err == nil {
			if string(old) != digest {
				return "", errors.New("repeated frame replay changed")
			}
			return digest, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return "", err
		}
	}
	previous, err := s.Engine.Get(ctx, []byte(prefix+"compact-repeated"))
	var legacy familyHeader
	var oldState repetition.FamilyState
	fresh := false
	if errors.Is(err, ErrNotFound) {
		head, headErr := (FamilyParts{s.Engine}).header(ctx, prefix)
		if headErr != nil && !errors.Is(headErr, ErrNotFound) {
			return "", headErr
		}
		if head.Frame {
			return "", errors.New("framed family lost its authoritative record")
		}
		if head.Digest != expected {
			return "", errors.New("repeated frame predecessor changed")
		}
		legacy = head
		fresh = true
	} else if err != nil {
		return "", err
	} else if familyHash(previous) != expected {
		return "", errors.New("repeated frame predecessor changed")
	}
	if !fresh {
		oldState, err = decodeRepeatedFrame(previous)
		if err != nil {
			return "", err
		}
	}
	marker, err := json.Marshal(familyHeader{Frame: true, Digest: digest})
	if err != nil {
		return "", err
	}
	rows := []Mutation{{Record: Record{[]byte(prefix + "compact-repeated"), raw}}, {Record: Record{[]byte(prefix + "head"), marker}}}
	if frameReceipt {
		rows = append(rows, Mutation{Record: Record{receipt, []byte(digest)}})
	}
	if fresh || oldState.ID != f.ID || !reflect.DeepEqual(oldState.Prototype, f.Prototype) {
		projection := repetition.FamilyState{Family: repetition.Family{ID: f.ID}, Prototype: f.Prototype}
		value, err := encodeRepeatedFrame(projection)
		if err != nil {
			return "", err
		}
		rows = append(rows, Mutation{Record: Record{[]byte(prefix + "compact-match"), value}})
	}
	if fresh || oldState.ID != f.ID || oldState.Epoch != f.Epoch || oldState.SupportSites != f.SupportSites || oldState.Exempt != f.Exempt {
		projection := repetition.FamilyState{Family: repetition.Family{ID: f.ID, Epoch: f.Epoch, SupportSites: f.SupportSites, Exempt: f.Exempt}}
		value, err := encodeRepeatedFrame(projection)
		if err != nil {
			return "", err
		}
		rows = append(rows, Mutation{Record: Record{[]byte(prefix + "compact-status"), value}})
	}
	if len(legacy.Fields) > 0 {
		unique := map[string]bool{}
		for _, field := range legacy.Fields {
			for _, ref := range field.Parts {
				unique[ref.Hash] = true
			}
		}
		garbage := familyGarbage{}
		for hash := range unique {
			garbage.Parts = append(garbage.Parts, hash)
		}
		sort.Strings(garbage.Parts)
		value, err := json.Marshal(garbage)
		if err != nil {
			return "", err
		}
		rows = append(rows, Mutation{Record: Record{[]byte(prefix + "gc/frame-" + familyHash([]byte(operation))), value}})
	}
	// The isolated kernel uses the same supplied synchronous engine commit. Its
	// caller supplies ownership and protection fences, just as FamilyParts.Apply.
	err = s.Engine.Commit(ctx, rows)
	return digest, err
}

func (s repeatedFramesStore) lookup(ctx context.Context, key, suffix string) (repetition.FamilyState, error) {
	raw, err := s.Engine.Get(ctx, []byte(familyPrefix(key)+suffix))
	if err != nil {
		return repetition.FamilyState{}, err
	}
	return decodeRepeatedFrame(raw)
}
func (s repeatedFramesStore) Candidate(ctx context.Context, key string) (repetition.FamilyState, error) {
	return s.lookup(ctx, key, "compact-match")
}
func (s repeatedFramesStore) Status(ctx context.Context, key string) (repetition.FamilyState, error) {
	return s.lookup(ctx, key, "compact-status")
}
