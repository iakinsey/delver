package originfrontier

// Versioned physical ownership, separate from scheduling state. Runtime readers
// use an immutable layout; the crawl's existing serialized operation owner is
// responsible for publishing administrative changes. There is no hot-path lock.
import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/iakinsey/delver/types"
)

type PhysicalShard struct{ ID, Path, Token string }
type Layout struct {
	Version  int
	Revision uint64
	Shards   []PhysicalShard
	Owners   []uint16
	CacheMiB int
}

func NewLayout(root string, count int) (Layout, error) {
	if count != 1 && count != 2 && count != 4 && count != 8 {
		return Layout{}, errors.New("unsupported physical shard count")
	}
	l := Layout{Version: 1, Revision: 1, CacheMiB: 64, Owners: make([]uint16, 4096)}
	for i := 0; i < count; i++ {
		id := string(types.NewV4())
		l.Shards = append(l.Shards, PhysicalShard{ID: id, Path: filepath.Join(root, id+".sqlite"), Token: string(types.NewV4())})
	}
	for b := range l.Owners {
		l.Owners[b] = uint16(b % count)
	}
	return l, l.Validate()
}
func (l Layout) Validate() error {
	if l.Version != 1 || l.Revision == 0 || len(l.Owners) != 4096 || (l.CacheMiB < 16 || l.CacheMiB > 1024) {
		return errors.New("unsupported frontier ownership manifest")
	}
	n := len(l.Shards)
	if n != 1 && n != 2 && n != 4 && n != 8 {
		return errors.New("invalid physical shard count")
	}
	ids, paths, tokens := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, s := range l.Shards {
		if s.ID == "" || s.Token == "" || !filepath.IsAbs(s.Path) || filepath.Clean(s.Path) != s.Path || ids[s.ID] || paths[s.Path] || tokens[s.Token] {
			return errors.New("invalid or duplicate physical ownership")
		}
		ids[s.ID], paths[s.Path], tokens[s.Token] = true, true, true
	}
	for _, s := range l.Owners {
		if int(s) >= n {
			return errors.New("virtual bucket has no physical owner")
		}
	}
	return nil
}

// ShardCacheMiB partitions one configured budget, including its remainder.
func (l Layout) ShardCacheMiB(shard int) int {
	budget := l.CacheMiB / len(l.Shards)
	if shard < l.CacheMiB%len(l.Shards) {
		budget++
	}
	return budget
}
func (l Layout) Owner(site string) int { return int(l.Owners[readyBucket(site, 4096)]) }
func (l Layout) Buckets(shard int) []int {
	out := []int{}
	for b, n := range l.Owners {
		if int(n) == shard {
			out = append(out, b)
		}
	}
	return out
}
func (l Layout) Moved(expected uint64, id, path, token string) (Layout, error) {
	if expected != l.Revision {
		return Layout{}, errors.New("frontier ownership revision conflict")
	}
	next := l
	next.Shards = append([]PhysicalShard(nil), l.Shards...)
	next.Owners = append([]uint16(nil), l.Owners...)
	found := false
	for i, s := range next.Shards {
		if s.ID == id {
			if token == s.Token {
				return Layout{}, errors.New("movement must fence the old token")
			}
			next.Shards[i].Path, next.Shards[i].Token = path, token
			found = true
		}
	}
	if !found {
		return Layout{}, errors.New("physical shard absent")
	}
	next.Revision++
	return next, next.Validate()
}
func WriteLayout(path string, l Layout) error {
	if err := l.Validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(l)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".ownership-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
func ReadLayout(path string) (Layout, error) {
	var l Layout
	f, err := os.Open(path)
	if err != nil {
		return l, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil {
		return l, err
	}
	if len(raw) > 1<<20 {
		return l, errors.New("oversized frontier manifest")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&l); err != nil {
		return l, err
	}
	var tail interface{}
	if err = decoder.Decode(&tail); err != io.EOF {
		return l, errors.New("invalid frontier manifest trailing data")
	}
	if err = l.Validate(); err != nil {
		return l, fmt.Errorf("frontier ownership: %w", err)
	}
	return l, nil
}
