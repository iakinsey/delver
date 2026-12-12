package frontiercodec

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/iakinsey/delver/protection"
)

// CompactEvidenceInspection identifies a matching record and its attributable
// family. It selects no adjacent sites and performs no write. ExpectedDigest
// pins the active generation for the caller's eventual owner commit.
type CompactEvidenceInspection struct {
	Matched                   bool
	FamilyKey, ExpectedDigest string
	Signature                 []uint64
}

func InspectCompactEvidenceRecord(ctx context.Context, reader Reader, row Record, match func(string) bool) (CompactEvidenceInspection, error) {
	if reader == nil || match == nil {
		return CompactEvidenceInspection{}, errors.New("pinned evidence reader and matcher required")
	}
	if err := ctx.Err(); err != nil {
		return CompactEvidenceInspection{}, err
	}
	refs := newEvidenceReferences(nil)
	if err := refs.visit(Mutation{Record: row}); err != nil {
		return CompactEvidenceInspection{}, err
	}
	// Packed numeric parts do not contain strings. Check embedded diagnostic
	// URLs conservatively too; unsupported opaque data cannot hide a location.
	if !json.Valid(row.Value) && !(len(row.Value) >= 3 && bytes.Equal(row.Value[:3], repeatedFrameMagic[:3])) {
		protection.References(string(row.Value), refs.add)
	}
	out := CompactEvidenceInspection{}
	for _, ref := range refs.sorted() {
		if match(ref) {
			out.Matched = true
			break
		}
	}
	if !out.Matched {
		return out, nil
	}
	var hash string
	key := string(row.Key)
	if strings.HasPrefix(key, "family/") {
		parts := strings.SplitN(key, "/", 3)
		if len(parts) != 3 {
			return CompactEvidenceInspection{}, errors.New("invalid family record key")
		}
		hash = parts[1]
	} else if strings.HasPrefix(key, "native/family-retired/") {
		parts := strings.SplitN(strings.TrimPrefix(key, "native/family-retired/"), "/", 2)
		if len(parts) != 2 {
			return CompactEvidenceInspection{}, errors.New("invalid retired family key")
		}
		hash = parts[0]
	} else if strings.HasPrefix(key, "native/family-directory/") {
		hash = strings.TrimPrefix(key, "native/family-directory/")
	} else {
		return out, nil
	}
	if raw, err := hex.DecodeString(hash); err != nil || len(raw) != 32 {
		return CompactEvidenceInspection{}, errors.New("invalid family identity")
	}
	directory, err := reader.Get(ctx, []byte("native/family-directory/"+hash))
	if err != nil {
		return CompactEvidenceInspection{}, err
	}
	if err := json.Unmarshal(directory, &out.FamilyKey); err != nil {
		return CompactEvidenceInspection{}, err
	}
	if !evidenceFamily(out.FamilyKey) || familyHash([]byte(out.FamilyKey)) != hash {
		return CompactEvidenceInspection{}, errors.New("unattributable matching family record")
	}
	header, err := (FamilyParts{evidenceCodecReader{reader}}).header(ctx, familyPrefix(out.FamilyKey))
	if errors.Is(err, ErrNotFound) {
		if strings.HasPrefix(out.FamilyKey, "trap/family/") {
			var retired retiredFamilyReferences
			if strings.HasPrefix(key, "native/family-retired/") && json.Unmarshal(row.Value, &retired) == nil && len(retired.Signature) == 64 {
				out.Signature = append([]uint64(nil), retired.Signature...)
			} else {
				rows, err := reader.Scan(ctx, familyRetiredPrefix(out.FamilyKey), nil, 128)
				if err != nil {
					return CompactEvidenceInspection{}, err
				}
				for _, record := range rows {
					if err := json.Unmarshal(record.Value, &retired); err != nil {
						return CompactEvidenceInspection{}, err
					}
					if len(retired.Signature) == 64 {
						out.Signature = append([]uint64(nil), retired.Signature...)
						break
					}
				}
				if len(out.Signature) != 64 {
					return CompactEvidenceInspection{}, errors.New("matching retired trap family lacks captured signature")
				}
			}
		}
		return out, nil
	}
	if err != nil {
		return CompactEvidenceInspection{}, err
	}
	out.ExpectedDigest = header.Digest
	return out, ctx.Err()
}
