package frontier

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

type DiskUsage struct {
	AllocatedBytes         int64  `json:"allocated_bytes"`
	Bytes                  int64  `json:"bytes"`
	ValueLogBytes          int64  `json:"value_log_bytes"`
	TableBytes             int64  `json:"table_bytes"`
	EstimatedObsoleteBytes int64  `json:"estimated_obsolete_bytes"`
	EstimatedEligibleFiles int64  `json:"estimated_eligible_files"`
	EstimateError          string `json:"estimate_error,omitempty"`
}

// InspectFiles reads filesystem metadata and Badger's discard estimates. It
// does not open the database or take its lock. Estimates may change during GC.
func InspectFiles(path string) (u DiskUsage, err error) {
	entries, e := os.ReadDir(path)
	if e != nil {
		return u, e
	}
	logs := map[uint64]int64{}
	var newest uint64
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, e := entry.Info()
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return u, e
		}
		u.Bytes += info.Size()
		if stat, ok := info.Sys().(*syscall.Stat_t); ok {
			u.AllocatedBytes += stat.Blocks * 512
		}
		switch filepath.Ext(entry.Name()) {
		case ".sst":
			u.TableBytes += info.Size()
		case ".vlog":
			u.ValueLogBytes += info.Size()
			id, e := strconv.ParseUint(entry.Name()[:len(entry.Name())-5], 10, 64)
			if e != nil {
				return u, e
			}
			logs[id] = info.Size()
			if id > newest {
				newest = id
			}
		}
	}
	file, e := os.Open(filepath.Join(path, "DISCARD"))
	if e != nil {
		u.EstimateError = e.Error()
		return u, nil
	}
	defer file.Close()
	stats := map[uint64]uint64{}
	var pair [16]byte
	for {
		_, e = io.ReadFull(file, pair[:])
		if e == io.EOF {
			break
		}
		if e != nil {
			u.EstimateError = fmt.Sprint(e)
			break
		}
		id, n := binary.BigEndian.Uint64(pair[:8]), binary.BigEndian.Uint64(pair[8:])
		if id != 0 && n > stats[id] {
			stats[id] = n
		}
	}
	for id, n := range stats {
		size, ok := logs[id]
		if !ok {
			continue
		}
		count := int64(min(n, uint64(size)))
		u.EstimatedObsoleteBytes += count
		if id != newest && count >= size/2 {
			u.EstimatedEligibleFiles++
		}
	}
	return u, nil
}
