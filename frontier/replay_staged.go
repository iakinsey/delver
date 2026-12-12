package frontier

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types/message"
)

type ReplayStagedRecord struct {
	Key              string                 `json:"key"`
	Receipt          string                 `json:"receipt"`
	Remaining        int                    `json:"remaining"`
	ID               uint64                 `json:"id,omitempty"`
	SourceURLID      uint64                 `json:"source_url_id,omitempty"`
	ScopeURLID       uint64                 `json:"scope_url_id,omitempty"`
	SourceEvidenceID int64                  `json:"source_evidence_id,omitempty"`
	SourceRepeated   bool                   `json:"source_repeated,omitempty"`
	Canonical        string                 `json:"canonical"`
	Site             string                 `json:"site"`
	HTTPOrigin       string                 `json:"http_origin"`
	Request          message.FetcherRequest `json:"request"`
}
type ReplayStagedCohort struct {
	Records                  int64  `json:"records"`
	Chunks                   int    `json:"chunks"`
	Inspected                int64  `json:"inspected"`
	OmittedBlocked           int64  `json:"omitted_blocked"`
	KnownIdentities          int64  `json:"known_identities"`
	UnexportedReceiptRecords int64  `json:"unexported_receipt_records"`
	LastKey                  string `json:"last_key"`
	Complete                 bool   `json:"complete"`
}

// ReplayStagedCohort exports runnable portions of receipt chunks from the owned
// snapshot, with exact requests and existing URL identities. Parked records may
// share their receipts; unexported coverage remains explicit. This is a bounded
// experimental cohort, not a resumable crawl or a full duplication census.
func (s *Store) ReplayStagedCohort(ctx context.Context, out io.Writer, after string, maxChunks int, match func(string) bool) (result ReplayStagedCohort, err error) {
	if match == nil || maxChunks < 1 || maxChunks > 4096 || after != "" && !strings.HasPrefix(after, "staged/") {
		return result, fmt.Errorf("bounded chunk count, staged cursor and captured policy required")
	}
	encoder := json.NewEncoder(out)
	err = s.view(func(tx *badger.Txn) error {
		prefix, err := primaryPrefix(tx)
		if err != nil {
			return err
		}
		model := originCatalogModel{}
		ids := map[string]uint64{}
		lookup := func(canonical string) (uint64, error) {
			if canonical == "" {
				return 0, nil
			}
			if id, found := ids[canonical]; found {
				return id, nil
			}
			var id uint64
			var err error
			if prefix == "mc/url/" {
				id, err = model.exactID(tx, canonical)
			} else {
				var c Candidate
				err = read(tx, "u/"+canonical, &c)
				if err == nil {
					id = uint64(c.Sequence)
				}
			}
			if errors.Is(err, badger.ErrKeyNotFound) {
				err = nil
				id = 0
			}
			if err != nil {
				return 0, err
			}
			if len(ids) == 8192 {
				clear(ids)
			}
			ids[canonical] = id
			return id, nil
		}
		marker := ""
		remaining := 0
		inChunk := 0
		classification := newRepeatedClassifier(s, tx)
		finishChunk := func() error {
			if marker == "" {
				return nil
			}
			if inChunk > remaining {
				return fmt.Errorf("staged records exceed their receipt count")
			}
			result.UnexportedReceiptRecords += int64(remaining - inChunk)
			return nil
		}
		opts := badger.DefaultIteratorOptions
		opts.Prefix = []byte("staged/")
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		start := opts.Prefix
		if after != "" {
			start = append([]byte(after), 0)
		}
		for it.Seek(start); it.ValidForPrefix(opts.Prefix); it.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			key := string(it.Item().Key())
			parts := strings.Split(key, "/")
			if len(parts) != 3 || len(parts[1]) != 64 {
				return fmt.Errorf("unsupported staged key schema")
			}
			if _, err = hex.DecodeString(parts[1]); err != nil {
				return fmt.Errorf("invalid staged delivery identity")
			}
			position, err := strconv.ParseUint(parts[2], 10, 64)
			if err != nil || fmt.Sprintf("%08d", position) != parts[2] {
				return fmt.Errorf("invalid staged position")
			}
			next := fmt.Sprintf("discovery/%s/%08d", parts[1], position-position%128)
			if next != marker {
				if err := finishChunk(); err != nil {
					return err
				}
				if result.Chunks == maxChunks {
					return nil
				}
				if err = read(tx, next, &remaining); err != nil {
					return fmt.Errorf("staged receipt missing: %w", err)
				}
				if remaining < 1 || remaining > 128 {
					return fmt.Errorf("invalid staged receipt count")
				}
				marker = next
				inChunk = 0
				classification = newRepeatedClassifier(s, tx)
				result.Chunks++
			}
			result.Inspected++
			inChunk++
			result.LastKey = key
			var request message.FetcherRequest
			if err = it.Item().Value(func(raw []byte) error {
				decoder := json.NewDecoder(bytes.NewReader(raw))
				decoder.DisallowUnknownFields()
				if err := decoder.Decode(&request); err != nil {
					return err
				}
				var extra interface{}
				if err := decoder.Decode(&extra); err != io.EOF {
					return fmt.Errorf("unexpected staged request trailing data")
				}
				return nil
			}); err != nil {
				return err
			}
			canonical, err := Normalize(request.URI, "")
			if err != nil {
				return err
			}
			blocked := false
			for _, ref := range []string{canonical, request.Origin, request.ScopeRoot} {
				if ref == "" {
					continue
				}
				parsed, err := url.Parse(ref)
				if err != nil || parsed.User != nil {
					return fmt.Errorf("invalid or credential-bearing captured reference")
				}
				if match(ref) {
					blocked = true
					break
				}
			}
			if blocked {
				result.OmittedBlocked++
				continue
			}
			id, err := lookup(canonical)
			if err != nil {
				return err
			}
			var refs [2]uint64
			for i, raw := range []string{request.Origin, request.ScopeRoot} {
				if raw == "" {
					continue
				}
				ref, err := Normalize(raw, "")
				if err != nil {
					return err
				}
				refs[i], err = lookup(ref)
				if err != nil {
					return err
				}
			}
			if id > 0 {
				result.KnownIdentities++
			}
			parsed, _ := url.Parse(canonical)
			var sourceID int64
			var repeated bool
			if request.Origin != "" {
				sourceID, err = classification.reference(request.Origin)
				if err != nil {
					return err
				}
				if s.repeatedSettings().Mode == "deprioritize" {
					repeated, err = classification.source(sourceID)
					if err != nil {
						return err
					}
				}
			}
			row := ReplayStagedRecord{Key: key, Receipt: marker, Remaining: remaining, ID: id, SourceURLID: refs[0], ScopeURLID: refs[1], SourceEvidenceID: sourceID, SourceRepeated: repeated, Canonical: canonical, Site: site.Key(canonical), HTTPOrigin: parsed.Scheme + "://" + parsed.Host, Request: request}
			if err = encoder.Encode(row); err != nil {
				return err
			}
			result.Records++
		}
		if err := finishChunk(); err != nil {
			return err
		}
		result.Complete = true
		return nil
	})
	return
}
