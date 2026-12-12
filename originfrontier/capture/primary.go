package capture

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"

	"github.com/iakinsey/delver/frontiermodel"
	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

// WritePrimaryProjection builds an isolated scheduling fixture from a freshly
// exported authoritative primary cohort. It does not migrate delivery queues,
// receipts, detector history or source staging; clone recovery is explicit.
func WritePrimaryProjection(ctx context.Context, input, expected, output string, shards int, policy *protection.Policy) (Counts, error) {
	var counts Counts
	if policy == nil || len(expected) != 64 {
		return counts, errors.New("verified input and current protection required")
	}
	if shards != 1 && shards != 2 && shards != 4 && shards != 8 {
		return counts, errors.New("unsupported shard count")
	}
	if _, err := os.Lstat(output); !os.IsNotExist(err) {
		return counts, errors.New("fresh projection destination required")
	}
	digest := policy.DestinationDigest()
	fence := policy.WriteFence()
	f, err := os.Open(input)
	if err != nil {
		return counts, err
	}
	defer f.Close()
	h := sha256.New()
	z, err := gzip.NewReader(io.TeeReader(f, h))
	if err != nil {
		return counts, err
	}
	defer z.Close()
	scan := bufio.NewScanner(z)
	scan.Buffer(make([]byte, 64<<10), 1<<20)
	cores := make([]*next.Core, shards)
	for i := range cores {
		cores[i] = next.NewCore()
	}
	var previous uint64
	for scan.Scan() {
		if err := ctx.Err(); err != nil {
			return counts, err
		}
		var row struct {
			ID           uint64                  `json:"id"`
			Site         string                  `json:"site"`
			HTTPOrigin   string                  `json:"http_origin"`
			Candidate    frontiermodel.Candidate `json:"candidate"`
			TrapExcluded bool                    `json:"trap_excluded"`
		}
		if err := json.Unmarshal(scan.Bytes(), &row); err != nil {
			return counts, err
		}
		c := row.Candidate
		u, err := url.Parse(c.Request.URI)
		if err != nil || u.User != nil || u.Hostname() == "" || row.ID <= previous || row.Site != site.Key(c.Request.URI) || row.HTTPOrigin != u.Scheme+"://"+u.Host {
			return counts, errors.New("invalid primary capture identity")
		}
		previous = row.ID
		counts.Scanned++
		if err := policy.Check(c.Request.URI); err != nil {
			return counts, fmt.Errorf("primary cohort requires current sanitization: %w", err)
		}
		owner := Owner(row.Site, shards)
		cores[owner].Remember(row.Site, c.Request.URI)
		if c.Terminal != 0 || row.TrapExcluded || c.State == "trap_parked" {
			continue
		}
		switch c.State {
		case "pending", "reserved", "dispatched":
		default:
			return counts, errors.New("unsupported active primary state")
		}
		work := next.Work{ID: row.ID, URL: c.Request.URI, Origin: row.HTTPOrigin, Site: row.Site, Source: c.Request.Origin, Scope: c.Request.ScopeRoot, Depth: c.Request.Depth, Hops: c.Request.Hops, Repeated: c.Repeated, RequestID: string(c.Request.RequestID), QueuedAt: c.Request.QueuedAt, ReadyAt: c.NextAttempt}
		metadata, _ := json.Marshal(struct {
			Attempt    int    `json:"attempt,omitempty"`
			Generation string `json:"frontier_generation,omitempty"`
		}{c.Request.Attempt, string(c.Request.FrontierGeneration)})
		work.Extra = string(metadata)
		clean, drop, _, err := next.SanitizeCapturedWork(work, policy)
		if err != nil {
			return counts, err
		}
		if drop {
			return counts, errors.New("primary fixture contains blocked work")
		}
		added, err := cores[owner].Add(clean)
		if err != nil || !added {
			return counts, errors.Join(errors.New("duplicate or invalid active primary"), err)
		}
		counts.Active++
		if c.State != "pending" {
			counts.CloneRecovered++
		}
	}
	if err = scan.Err(); err != nil {
		return counts, err
	}
	// Include trailing compressed bytes in the source hash, rejecting corruption
	// through gzip's checksum before any fixture is made visible.
	if _, err = io.Copy(io.Discard, z); err != nil {
		return counts, err
	}
	if hex.EncodeToString(h.Sum(nil)) != expected {
		return counts, errors.New("primary capture checksum mismatch")
	}
	if err = fence(); err != nil {
		return counts, err
	}
	p := projection{Version: 1, OwnersSHA: expected, RecordsSHA: expected, ProtectionDigest: digest, Counts: counts}
	for _, core := range cores {
		p.Owners = append(p.Owners, core.WarmSnapshot())
	}
	return counts, writeProjectionFile(ctx, output, p)
}
