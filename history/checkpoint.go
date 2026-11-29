package history

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

type conversionCheckpoint struct {
	Version        int               `json:"version"`
	SourceDevice   uint64            `json:"source_device"`
	SourceInode    uint64            `json:"source_inode"`
	SourceSize     int64             `json:"source_size"`
	SourceModified int64             `json:"source_modified"`
	OriginalStart  int64             `json:"original_start"`
	SegmentBytes   int64             `json:"segment_bytes"`
	Next           manifest          `json:"next"`
	Checksums      map[string]string `json:"checksums"`
}

func loadConversion(path string) (*conversionCheckpoint, error) {
	raw, e := os.ReadFile(path + ".history.conversion.json")
	if os.IsNotExist(e) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	var c conversionCheckpoint
	if e = json.Unmarshal(raw, &c); e != nil {
		return nil, e
	}
	if c.Version != 1 || c.SourceSize < 0 || c.OriginalStart < 0 || c.Next.ActiveStart < c.OriginalStart || c.Next.ActiveStart-c.OriginalStart > c.SourceSize {
		return nil, fmt.Errorf("invalid conversion checkpoint")
	}
	if e = c.Next.validate(); e != nil {
		return nil, e
	}
	for name, digest := range c.Checksums {
		if filepath.Base(name) != name || len(digest) != 64 {
			return nil, fmt.Errorf("invalid conversion checksum")
		}
	}
	return &c, nil
}
func checksumFile(path string) (string, error) {
	f, e := os.Open(path)
	if e != nil {
		return "", e
	}
	defer f.Close()
	h := sha256.New()
	if _, e = io.Copy(h, f); e != nil {
		return "", e
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}
func discardConversionLocked(path string) error {
	c, e := loadConversion(path)
	if e != nil {
		return e
	}
	if c == nil {
		return nil
	}
	keep := map[string]bool{}
	m, e := load(path)
	if e != nil {
		return e
	}
	if m != nil {
		for _, s := range m.Segments {
			keep[s.Name] = true
		}
	}
	if _, e = os.Stat(path + ".history.pending"); e == nil {
		return fmt.Errorf("recover pending history transition before discarding conversion")
	}
	for name := range c.Checksums {
		if !keep[name] {
			if e = os.Remove(filepath.Join(filepath.Dir(path), name)); e != nil && !os.IsNotExist(e) {
				return e
			}
		}
	}
	if e = os.Remove(path + ".history.conversion.json"); e != nil && !os.IsNotExist(e) {
		return e
	}
	return syncDir(path)
}

// DiscardConversion removes only uncommitted copies; logical history remains.
func DiscardConversion(path string) error {
	mu := pathLock(path)
	mu.Lock()
	defer mu.Unlock()
	if e := recoverPending(path); e != nil {
		return e
	}
	return discardConversionLocked(path)
}
