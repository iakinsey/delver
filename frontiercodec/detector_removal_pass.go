package frontiercodec

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"strings"
)

// CompactDetectorCursor belongs to an existing cleanup operation. Advance it
// only after committing the returned mutations. A deleted seek key remains a
// valid cursor; restarting from zero is also safe. Family parts have their own
// durable removal protocol and are deliberately outside this cursor.
type CompactDetectorCursor struct {
	Prefix int
	After  []byte
}

type CompactDetectorRemovalPass struct {
	Cursor    CompactDetectorCursor
	Scanned   int
	Complete  bool
	Mutations []Mutation
}

// PrepareCompactDetectorRemovalPass uses the same ordinary-metadata rules as
// the retained detector cleanup. It prepares at most 63 rows / 127 mutations
// against one pinned owner view; it never commits, selects other sites, or
// claims family, URL, queue, report or recovery-copy cleanup completion.
func PrepareCompactDetectorRemovalPass(ctx context.Context, reader Reader, cursor CompactDetectorCursor, match func(string) bool, verify bool) (CompactDetectorRemovalPass, error) {
	return PrepareCompactDetectorRemovalPassWithWriteMatch(ctx, reader, cursor, match, match, verify)
}

// writeMatch may additionally suppress independently quarantined references
// within a selected record. It does not select more records for this operation.
func PrepareCompactDetectorRemovalPassWithWriteMatch(ctx context.Context, reader Reader, cursor CompactDetectorCursor, match, writeMatch func(string) bool, verify bool) (CompactDetectorRemovalPass, error) {
	if reader == nil || match == nil || writeMatch == nil || cursor.Prefix < 0 || cursor.Prefix > len(ordinaryDetectorPrefixes) {
		return CompactDetectorRemovalPass{}, errors.New("invalid ordinary detector cleanup input")
	}
	if err := ctx.Err(); err != nil {
		return CompactDetectorRemovalPass{}, err
	}
	if cursor.Prefix == len(ordinaryDetectorPrefixes) {
		if len(cursor.After) != 0 {
			return CompactDetectorRemovalPass{}, errors.New("completed detector cursor has a seek key")
		}
		return CompactDetectorRemovalPass{Cursor: cursor, Complete: true}, nil
	}
	prefix := ordinaryDetectorPrefixes[cursor.Prefix]
	if len(cursor.After) != 0 && !bytes.HasPrefix(cursor.After, []byte(prefix)) {
		return CompactDetectorRemovalPass{}, errors.New("detector cleanup cursor outside namespace")
	}
	// Leave room for the paired host-routing deletion and one revision update
	// in the same durable transaction (and the caller's operation cursor).
	limit := 63
	if prefix == "trap/pattern/" {
		limit = 40
	}
	rows, err := reader.Scan(ctx, []byte(prefix), cursor.After, limit)
	if err != nil {
		return CompactDetectorRemovalPass{}, err
	}
	if len(rows) > limit {
		return CompactDetectorRemovalPass{}, errors.New("unbounded detector cleanup reader")
	}
	out := CompactDetectorRemovalPass{Cursor: CompactDetectorCursor{Prefix: cursor.Prefix, After: bytes.Clone(cursor.After)}, Scanned: len(rows)}
	changes := map[string]Mutation{}
	previous := cursor.After
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return CompactDetectorRemovalPass{}, err
		}
		if !bytes.HasPrefix(row.Key, []byte(prefix)) || len(previous) > 0 && bytes.Compare(row.Key, previous) <= 0 {
			return CompactDetectorRemovalPass{}, errors.New("detector cleanup reader returned an invalid range")
		}
		previous = row.Key
		clean, changed, err := detectorRowMatches(row, match)
		if err != nil {
			return CompactDetectorRemovalPass{}, err
		}
		if !changed {
			continue
		}
		if verify {
			return CompactDetectorRemovalPass{}, errors.New("blocked reference remains in detector metadata")
		}
		clean, _, err = detectorRowMatches(row, writeMatch)
		if err != nil {
			return CompactDetectorRemovalPass{}, err
		}
		if prefix == "native/trap-owner-effects/" {
			clean, err = cleanTrapOwnerEffects(row.Value, writeMatch)
			if err != nil {
				return CompactDetectorRemovalPass{}, err
			}
		} else if strings.HasPrefix(prefix, "repeated/") || strings.HasPrefix(prefix, "native/") || strings.HasPrefix(prefix, "trap/pattern") {
			clean = nil
		}

		changes[string(row.Key)] = Mutation{Record: Record{Key: bytes.Clone(row.Key), Value: bytes.Clone(clean)}, Delete: clean == nil}
		if prefix == "trap/pattern/" {
			key := []byte("trap/pattern-hold/" + strings.TrimPrefix(string(row.Key), prefix))
			changes[string(key)] = Mutation{Record: Record{Key: key}, Delete: true}
			key = []byte("trap/survey-hold/" + strings.TrimPrefix(string(row.Key), prefix))
			changes[string(key)] = Mutation{Record: Record{Key: key}, Delete: true}
		}
		if prefix == "repeated/site/" {
			key := []byte("native/repeated-host-routing/" + strings.TrimPrefix(string(row.Key), prefix))
			changes[string(key)] = Mutation{Record: Record{Key: key}, Delete: true}
		}
	}
	for _, row := range changes {
		out.Mutations = append(out.Mutations, row)
	}
	if len(changes) > 0 {
		buffer := newBufferedEngine(evidenceCodecReader{reader})
		if err := incrementNative(ctx, buffer, "native/evidence-routing"); err != nil {
			return CompactDetectorRemovalPass{}, err
		}
		for _, row := range buffer.writes {
			out.Mutations = append(out.Mutations, row)
		}
	}
	sort.Slice(out.Mutations, func(i, j int) bool { return bytes.Compare(out.Mutations[i].Key, out.Mutations[j].Key) < 0 })
	if len(rows) < limit {
		out.Cursor.Prefix++
		out.Cursor.After = nil
		out.Complete = out.Cursor.Prefix == len(ordinaryDetectorPrefixes)
	} else {
		out.Cursor.After = bytes.Clone(rows[len(rows)-1].Key)
	}
	if err := ctx.Err(); err != nil {
		return CompactDetectorRemovalPass{}, err
	}
	return out, nil
}
