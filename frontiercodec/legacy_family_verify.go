package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
)

type LegacyFamilyVerification struct{ Observations, UnavailableProfiles, PreparedRecords, PreparedBytes int64 }
type legacyFamilyVerificationReader map[string][]byte

func (r legacyFamilyVerificationReader) Get(ctx context.Context, k []byte) ([]byte, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	v, ok := r[string(k)]
	if !ok {
		return nil, ErrNotFound
	}
	return bytes.Clone(v), nil
}
func (r legacyFamilyVerificationReader) Scan(ctx context.Context, p, a []byte, n int) ([]Record, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	if n < 1 || n > 128 {
		return nil, errors.New("bounded verification scan required")
	}
	keys := []string{}
	for k := range r {
		if bytes.HasPrefix([]byte(k), p) && (len(a) == 0 || bytes.Compare([]byte(k), a) > 0) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	rows := make([]Record, 0, min(n, len(keys)))
	for _, k := range keys[:min(n, len(keys))] {
		rows = append(rows, Record{[]byte(k), bytes.Clone(r[k])})
	}
	return rows, nil
}

// VerifyLegacyFamilyConversion checks exact retained logical state in an
// ephemeral, single-family reader. It has no database or network capability.
// Callers apply current protection before handing captured metadata to it.
func VerifyLegacyFamilyConversion(ctx context.Context, row frontier.ReplayDetectorRecord) (LegacyFamilyVerification, error) {
	var out LegacyFamilyVerification
	reader := legacyFamilyVerificationReader{}
	var rows []Mutation
	var e error
	switch {
	case strings.HasPrefix(row.Key, "repeated/family/"):
		rows, e = PrepareLegacyRepeatedFamily(ctx, reader, "verify", row)
	case strings.HasPrefix(row.Key, "trap/family/"):
		rows, e = PrepareLegacyTrapFamily(ctx, row)
	default:
		return out, errors.New("typed family record required")
	}
	if e != nil {
		return out, e
	}
	for _, r := range rows {
		if r.Delete {
			delete(reader, string(r.Key))
		} else {
			reader[string(r.Key)] = bytes.Clone(r.Value)
		}
		out.PreparedRecords++
		out.PreparedBytes += int64(len(r.Key) + len(r.Value))
	}
	key := familyDirectoryKey(row.Key)
	reverse, e := LegacyFamilyRecord(ctx, reader, Record{key, reader[string(key)]})
	if e != nil {
		return out, e
	}
	if strings.HasPrefix(row.Key, "repeated/") {
		var original, restored repetition.FamilyState
		if e = json.Unmarshal(row.Value, &original); e != nil {
			return out, e
		}
		if e = json.Unmarshal(reverse.Value, &restored); e != nil {
			return out, e
		}
		if !reflect.DeepEqual(original, restored) {
			return out, errors.New("repeated family logical round trip differs")
		}
		state, e := ReadRepeatedOwnerState(ctx, reader, original.ID)
		if e != nil {
			return out, e
		}
		out.Observations, out.UnavailableProfiles, e = LegacyRepeatedCoverage(ctx, state)
		if e != nil {
			return out, e
		}
	} else {
		var original, restored trap.Family
		if e = json.Unmarshal(row.Value, &original); e != nil {
			return out, e
		}
		if e = json.Unmarshal(reverse.Value, &restored); e != nil {
			return out, e
		}
		if !reflect.DeepEqual(original, restored) {
			return out, errors.New("trap family logical round trip differs")
		}
		out.Observations = int64(len(original.Observations))
	}
	return out, nil
}
