// Package capture is an experimental data importer, not a frontier compatibility
// layer. It projects permitted captured URLs and wire metadata into new Work.
// It does not import old ordering keys, transactions, receipts, or state reducers.
package capture

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	next "github.com/iakinsey/delver/originfrontier"
	"hash/fnv"
	"io"
	"os"
)

type Spec struct {
	ProjectionPath, ProjectionSHA256             string
	Owners, Records, OwnersSHA256, RecordsSHA256 string
	Shards                                       int
	RememberHistory                              bool
	Progress                                     func(Counts)
}
type Counts struct{ Scanned, Active, CloneRecovered int }
type Row struct {
	ID      uint64 `json:"id"`
	URL     string `json:"uri"`
	Origin  string `json:"origin"`
	Site    string `json:"site"`
	Class   int    `json:"class"`
	Payload struct {
		Request struct {
			Depth, Hops int
			Source      string `json:"origin"`
			Scope       string `json:"scope_root"`
		}
	} `json:"payload"`
}

func Bucket(site string) uint16 {
	h := fnv.New64a()
	h.Write([]byte(site))
	return uint16(h.Sum64() & 4095)
}
func Owner(site string, shards int) int { return int(Bucket(site)) % shards }
func ReadVerified(ctx context.Context, path, expected string, visit func([]byte) error) error {
	if len(expected) != 64 {
		return errors.New("verified capture hash required")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	s := bufio.NewScanner(io.TeeReader(f, h))
	s.Buffer(make([]byte, 64<<10), 16<<20)
	for s.Scan() {
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = visit(s.Bytes()); err != nil {
			return err
		}
	}
	if err = s.Err(); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != expected {
		return fmt.Errorf("capture checksum mismatch: %s", path)
	}
	return nil
}
func Load(ctx context.Context, spec Spec) ([]*next.Core, Counts, error) {
	var counts Counts
	if spec.Shards != 1 && spec.Shards != 2 && spec.Shards != 4 && spec.Shards != 8 {
		return nil, counts, errors.New("unsupported shard count")
	}
	active := map[uint64]string{}
	if err := ReadVerified(ctx, spec.Owners, spec.OwnersSHA256, func(raw []byte) error {
		var r struct {
			Row   Row
			State string
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			return err
		}
		if r.Row.ID == 0 {
			return errors.New("zero captured identity")
		}
		if _, ok := active[r.Row.ID]; ok {
			return errors.New("duplicate captured active identity")
		}
		active[r.Row.ID] = r.State
		return nil
	}); err != nil {
		return nil, counts, err
	}
	cores := make([]*next.Core, spec.Shards)
	for i := range cores {
		cores[i] = next.NewCore()
	}
	if err := ReadVerified(ctx, spec.Records, spec.RecordsSHA256, func(raw []byte) error {
		counts.Scanned++
		if spec.Progress != nil && counts.Scanned%100000 == 0 {
			spec.Progress(counts)
		}
		var r Row
		if spec.RememberHistory {
			// Every row contributes a fingerprint. Decode it once rather than
			// scanning the entire JSON record for both a header and its body.
			if err := json.Unmarshal(raw, &r); err != nil {
				return err
			}
		} else {
			var header struct {
				ID uint64 `json:"id"`
			}
			if err := json.Unmarshal(raw, &header); err != nil {
				return err
			}
			if _, present := active[header.ID]; !present {
				return nil
			}
			if err := json.Unmarshal(raw, &r); err != nil {
				return err
			}
		}
		state, isActive := active[r.ID]
		owner := Owner(r.Site, spec.Shards)
		if spec.RememberHistory {
			cores[owner].Remember(r.Site, r.URL)
		}
		if !isActive {
			return nil
		}
		added, err := cores[owner].Add(next.Work{ID: r.ID, URL: r.URL, Origin: r.Origin, Site: r.Site, Source: r.Payload.Request.Source, Scope: r.Payload.Request.Scope, Depth: r.Payload.Request.Depth, Hops: r.Payload.Request.Hops, Repeated: r.Class != 0})
		if err != nil {
			return err
		}
		if !added {
			return errors.New("duplicate captured active URL")
		}
		counts.Active++
		if state != "pending" {
			counts.CloneRecovered++
		}
		return nil
	}); err != nil {
		return nil, counts, err
	}
	if counts.Active != len(active) {
		return nil, counts, fmt.Errorf("incomplete capture: active=%d expected=%d", counts.Active, len(active))
	}
	return cores, counts, nil
}
