package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"sort"
	"strings"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

// Family mutations can retain references to members other than the triggering
// site. Track both read parts and written parts: an unchanged content-addressed
// observation may still be referenced by the replacement family header.
type evidenceReferences struct {
	refs []string
	seen map[string]bool
}

// CompactMutationWriteReferences returns destinations that a prepared commit
// would retain. Unlike an analysis read fence, deletion-only keys do not need
// admission: blocking a destination must never prevent its own removal.
func CompactMutationWriteReferences(rows []Mutation) ([]string, error) {
	references := newEvidenceReferences(nil)
	for _, row := range rows {
		if row.Delete {
			continue
		}
		if err := references.visit(row); err != nil {
			return nil, err
		}
	}
	return references.sorted(), nil
}

func newEvidenceReferences(refs []string) *evidenceReferences {
	r := &evidenceReferences{refs: append([]string(nil), refs...), seen: map[string]bool{}}
	for _, ref := range refs {
		r.add(ref)
	}
	return r
}

func (r *evidenceReferences) add(raw string) bool {
	if normalized, err := protection.NormalizeDestination(raw); err == nil && !r.seen[normalized] {
		r.seen[normalized] = true
		r.refs = append(r.refs, normalized)
	}
	return false // Reference inspection never removes metadata.
}

func (r *evidenceReferences) visit(row Mutation) error {
	for _, part := range strings.Split(string(row.Key), "/") {
		if strings.Contains(part, ".") || net.ParseIP(part) != nil {
			r.add(site.HTTPURL(part))
		}
	}
	if row.Delete {
		return nil
	}
	if len(row.Value) >= 3 && bytes.Equal(row.Value[:3], repeatedFrameMagic[:3]) {
		family, err := decodeRepeatedFrame(row.Value)
		if err != nil {
			return err
		}
		repeatedFrameReferences(family, r.add)
	}
	if json.Valid(row.Value) {
		_, _, err := protection.SanitizeJSON(row.Value, r.add)
		return err
	}
	return nil
}

func (r *evidenceReferences) sorted() []string {
	sort.Strings(r.refs)
	return r.refs
}

type referencedEvidenceReader struct {
	Reader
	references *evidenceReferences
}

func (r referencedEvidenceReader) Get(ctx context.Context, key []byte) ([]byte, error) {
	raw, err := r.Reader.Get(ctx, key)
	if err == nil {
		err = r.references.visit(Mutation{Record: Record{Key: key, Value: raw}})
	}
	return raw, err
}

func (r referencedEvidenceReader) Scan(ctx context.Context, prefix, after []byte, limit int) ([]Record, error) {
	rows, err := r.Reader.Scan(ctx, prefix, after, limit)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if err := r.references.visit(Mutation{Record: row}); err != nil {
			return nil, err
		}
	}
	return rows, nil
}
