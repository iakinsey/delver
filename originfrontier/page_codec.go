package originfrontier

// Durable pages share repeated metadata strings and store only each URL's
// origin-relative suffix. There are no per-URL scheduling keys. The bounded
// decoder also reads the earlier JSON fixtures without changing their state.
import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const pageMagic = "DPG1"

// Legacy JSON pages may use the whole encoded limit for string values. Allow
// their decoded Go headers too, while bounding dictionary expansion.
const maximumDecodedPageBytes = 2 * maximumPageEventBytes

func pageDecodedSize(work []Work) int64 {
	var n int64
	for _, w := range work {
		n += 256 + int64(len(w.URL)) + int64(len(w.Origin)) + int64(len(w.Site)) + int64(len(w.Source)) + int64(len(w.Scope)) + int64(len(w.MessageID)) + int64(len(w.RequestID)) + int64(len(w.Extra)) + int64(len(w.LastError))
	}
	return n
}
func encodePage(work []Work) ([]byte, error) {
	if len(work) < 1 || len(work) > 128 || pageDecodedSize(work) > maximumDecodedPageBytes {
		return nil, errors.New("page exceeds decoded work bound")
	}
	dict := []string{""}
	ids := map[string]uint64{"": 0}
	intern := func(s string) uint64 {
		if id, ok := ids[s]; ok {
			return id
		}
		id := uint64(len(dict))
		dict = append(dict, s)
		ids[s] = id
		return id
	}
	type row struct {
		strings [9]uint64
		values  [8]uint64
	}
	rows := make([]row, len(work))
	for i, w := range work {
		suffix := w.URL
		if !strings.HasPrefix(suffix, w.Origin) {
			return nil, errors.New("page URL does not belong to its origin")
		}
		suffix = strings.TrimPrefix(suffix, w.Origin)
		for j, s := range []string{suffix, w.Origin, w.Site, w.Source, w.Scope, w.MessageID, w.RequestID, w.Extra, w.LastError} {
			rows[i].strings[j] = intern(s)
		}
		flag := uint64(0)
		if w.Repeated {
			flag = 1
		}
		if w.RepeatedExempt {
			if w.Repeated {
				return nil, errors.New("conflicting page priority bits")
			}
			flag = 2
		}
		if w.Retry {
			flag |= 4
		}
		rows[i].values = [8]uint64{w.ID, zigzag(int64(w.Depth)), zigzag(int64(w.Hops)), flag, zigzag(w.ReadyAt), zigzag(w.QueuedAt), zigzag(int64(w.State)), zigzag(int64(w.QueueAttempts))}
	}
	raw := append([]byte(nil), pageMagic...)
	raw = binary.AppendUvarint(raw, uint64(len(work)))
	raw = binary.AppendUvarint(raw, uint64(len(dict)))
	for _, s := range dict {
		raw = binary.AppendUvarint(raw, uint64(len(s)))
		raw = append(raw, s...)
	}
	for _, r := range rows {
		for _, v := range r.strings {
			raw = binary.AppendUvarint(raw, v)
		}
		for _, v := range r.values {
			raw = binary.AppendUvarint(raw, v)
		}
	}
	if len(raw) > maximumPageEventBytes {
		return nil, errors.New("page exceeds encoded byte bound")
	}
	return raw, nil
}
func zigzag(v int64) uint64   { return uint64(v<<1) ^ uint64(v>>63) }
func unzigzag(v uint64) int64 { return int64(v>>1) ^ -int64(v&1) }
func decodePage(raw []byte) ([]Work, error) {
	if len(raw) > maximumPageEventBytes {
		return nil, errors.New("oversized durable page")
	}
	if !strings.HasPrefix(stringPrefix(raw, len(pageMagic)), pageMagic) {
		var work []Work
		if err := json.Unmarshal(raw, &work); err != nil {
			return nil, err
		}
		if len(work) < 1 || len(work) > 128 {
			return nil, errors.New("invalid legacy page bound")
		}
		return work, nil
	}
	offset := len(pageMagic)
	take := func() (uint64, error) {
		if offset >= len(raw) {
			return 0, errors.New("truncated page integer")
		}
		v, n := binary.Uvarint(raw[offset:])
		if n <= 0 {
			return 0, errors.New("invalid page integer")
		}
		offset += n
		return v, nil
	}
	count, err := take()
	if err != nil {
		return nil, err
	}
	names, err := take()
	if err != nil {
		return nil, err
	}
	if count < 1 || count > 128 || names < 1 || names > 1+count*9 {
		return nil, errors.New("invalid page directory bounds")
	}
	dict := make([]string, int(names))
	for i := range dict {
		n, e := take()
		if e != nil {
			return nil, e
		}
		if n > uint64(len(raw)-offset) {
			return nil, errors.New("truncated page string")
		}
		dict[i] = string(raw[offset : offset+int(n)])
		offset += int(n)
	}
	if dict[0] != "" {
		return nil, errors.New("invalid empty page string")
	}
	work := make([]Work, int(count))
	var expanded int64
	for i := range work {
		var s [9]string
		var v [8]uint64
		for j := range s {
			index, e := take()
			if e != nil {
				return nil, e
			}
			if index >= uint64(len(dict)) {
				return nil, errors.New("page string outside directory")
			}
			s[j] = dict[index]
		}
		for j := range v {
			v[j], err = take()
			if err != nil {
				return nil, err
			}
		}
		if v[3] > 6 || v[3]&3 == 3 {
			return nil, errors.New("invalid page priority bit")
		}
		ints := [4]int64{unzigzag(v[1]), unzigzag(v[2]), unzigzag(v[6]), unzigzag(v[7])}
		for _, n := range ints {
			if int64(int(n)) != n {
				return nil, errors.New("page integer exceeds platform range")
			}
		}
		if len(s[1]) > maximumPageEventBytes-len(s[0]) {
			return nil, errors.New("page URL exceeds byte bound")
		}
		expanded += 256 + int64(len(s[1]))
		for _, text := range s {
			expanded += int64(len(text))
		}
		if expanded > maximumDecodedPageBytes {
			return nil, errors.New("page expands beyond decoded work bound")
		}
		work[i] = Work{ID: v[0], URL: s[1] + s[0], Origin: s[1], Site: s[2], Source: s[3], Scope: s[4], MessageID: s[5], RequestID: s[6], Extra: s[7], LastError: s[8], Depth: int(ints[0]), Hops: int(ints[1]), Retry: v[3]&4 != 0, Repeated: v[3]&3 == 1, RepeatedExempt: v[3]&3 == 2, ReadyAt: unzigzag(v[4]), QueuedAt: unzigzag(v[5]), State: int(ints[2]), QueueAttempts: int(ints[3])}
	}
	if offset != len(raw) {
		return nil, fmt.Errorf("page has %d trailing bytes", len(raw)-offset)
	}
	if pageDecodedSize(work) > maximumDecodedPageBytes {
		return nil, errors.New("page expands beyond decoded work bound")
	}
	return work, nil
}
func stringPrefix(raw []byte, n int) string {
	if len(raw) < n {
		n = len(raw)
	}
	return string(raw[:n])
}

func decodeIntoPage(raw []byte, out *[]Work) error {
	work, err := decodePage(raw)
	if err == nil {
		*out = work
	}
	return err
}
