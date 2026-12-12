package capture

// Compact projections are private test fixtures, not a production database or
// checkpoint format. Prepare once from verified captures, then reuse unchanged
// for comparisons instead of parsing gigabytes of legacy JSON before each run.
import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"

	next "github.com/iakinsey/delver/originfrontier"
)

type projection struct {
	Version                                 int
	OwnersSHA, RecordsSHA, ProtectionDigest string
	Counts                                  Counts
	Owners                                  []next.WarmState
}

func WriteProjection(ctx context.Context, path string, spec Spec, digest string) (Counts, error) {
	if !spec.RememberHistory || len(digest) != 64 {
		return Counts{}, errors.New("history and verified protection digest required")
	}
	cores, counts, err := Load(ctx, spec)
	if err != nil {
		return counts, err
	}
	p := projection{Version: 1, OwnersSHA: spec.OwnersSHA256, RecordsSHA: spec.RecordsSHA256, ProtectionDigest: digest, Counts: counts}
	for _, c := range cores {
		p.Owners = append(p.Owners, c.WarmSnapshot())
	}
	return counts, writeProjectionFile(ctx, path, p)
}

func writeProjectionFile(ctx context.Context, path string, p projection) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".projection-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	z, err := gzip.NewWriterLevel(f, gzip.BestSpeed)
	if err == nil {
		err = gob.NewEncoder(z).Encode(p)
	}
	if z != nil {
		err = errors.Join(err, z.Close())
	}
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func LoadProjection(ctx context.Context, path, expected string, spec Spec, digest string) ([]*next.Core, Counts, error) {
	var counts Counts
	if spec.Shards != 1 && spec.Shards != 2 && spec.Shards != 4 && spec.Shards != 8 {
		return nil, counts, errors.New("unsupported shard count")
	}
	p, err := readProjection(ctx, path, expected, spec, digest)
	if err != nil {
		return nil, counts, err
	}
	// Repartition only initial fixture data. This is not online shard movement.
	states := make([]next.WarmState, spec.Shards)
	for i := range states {
		states[i].Seen = map[string][]uint64{}
	}
	active := 0
	for _, owner := range p.Owners {
		if owner.History != nil {
			return nil, counts, errors.New("initial capture projection cannot repartition bounded history; use a native checkpoint")
		}
		if err = ctx.Err(); err != nil {
			return nil, counts, err
		}
		for _, work := range owner.Pending {
			i := Owner(work.Site, spec.Shards)
			states[i].Pending = append(states[i].Pending, work)
			active++
		}
		for site, hashes := range owner.Seen {
			i := Owner(site, spec.Shards)
			states[i].Seen[site] = append(states[i].Seen[site], hashes...)
		}
	}
	if active != p.Counts.Active {
		return nil, counts, errors.New("projection active count mismatch")
	}
	cores := make([]*next.Core, spec.Shards)
	for i, state := range states {
		if cores[i], err = next.RestoreWarm(state); err != nil {
			return nil, counts, err
		}
	}
	return cores, p.Counts, nil
}

func readProjection(ctx context.Context, path, expected string, spec Spec, digest string) (projection, error) {
	if err := ctx.Err(); err != nil {
		return projection{}, err
	}
	f, err := os.Open(path)
	if err != nil {
		return projection{}, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, 512<<20+1))
	if err != nil {
		return projection{}, err
	}
	if n > 512<<20 || len(expected) != 64 || hex.EncodeToString(h.Sum(nil)) != expected {
		return projection{}, errors.New("projection size or hash mismatch")
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return projection{}, err
	}
	z, err := gzip.NewReader(f)
	if err != nil {
		return projection{}, err
	}
	defer z.Close()
	var p projection
	if err = gob.NewDecoder(io.LimitReader(z, 512<<20)).Decode(&p); err != nil {
		return projection{}, err
	}
	if p.Version != 1 || p.OwnersSHA != spec.OwnersSHA256 || p.RecordsSHA != spec.RecordsSHA256 || p.ProtectionDigest != digest {
		return projection{}, errors.New("projection source or protection revision mismatch")
	}
	return p, nil
}
