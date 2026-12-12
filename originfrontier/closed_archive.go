package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/cockroachdb/pebble/v2"
)

type closedArchiveMarker struct {
	Operation, Source, Target string
	Layout                    Layout
}

// RetireClosedSpineLayout relocates a paused, closed resource within its run
// directory. It neither copies nor deletes database records. Normal Pebble
// shared locks reject an active writer and stay held across the rename. The
// workspace migration fence prevents workers reopening the old location.
// The marker permits recovery after rename but before manifest publication.
func RetireClosedSpineLayout(ctx context.Context, source, target, operation string) (result Layout, resultErr error) {
	var empty Layout
	if operation == "" || len(operation) > 256 || len(nativeMetadataURLs(operation)) > 0 || !filepath.IsAbs(source) || !filepath.IsAbs(target) || filepath.Clean(source) != source || filepath.Clean(target) != target || source == target || filepath.Dir(source) != filepath.Dir(target) {
		return empty, errors.New("owned sibling archive paths and stable operation required")
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	sourceInfo, sourceErr := os.Lstat(source)
	targetInfo, targetErr := os.Lstat(target)
	for _, info := range []os.FileInfo{sourceInfo, targetInfo} {
		if info != nil && (!info.IsDir() || info.Mode()&os.ModeSymlink != 0) {
			return empty, errors.New("archive roots must be owned directories")
		}
	}
	root := source
	var marker closedArchiveMarker
	if sourceErr == nil {
		if !os.IsNotExist(targetErr) {
			return empty, errors.New("archive destination already exists")
		}
		layout, err := ReadLayout(filepath.Join(source, "ownership.json"))
		if err != nil {
			return empty, err
		}
		marker = closedArchiveMarker{operation, source, target, layout}
	} else if os.IsNotExist(sourceErr) && targetErr == nil {
		root = target
		raw, err := os.ReadFile(filepath.Join(target, "retirement.json"))
		if err != nil {
			return empty, err
		}
		if len(raw) > 1<<20 || json.Unmarshal(raw, &marker) != nil || marker.Operation != operation || marker.Source != source || marker.Target != target {
			return empty, errors.New("archive recovery identity mismatch")
		}
	} else {
		return empty, errors.Join(errors.New("closed frontier source or archive required"), sourceErr, targetErr)
	}
	if err := marker.Layout.Validate(); err != nil {
		return empty, err
	}
	next := marker.Layout
	next.Shards = append([]PhysicalShard(nil), next.Shards...)
	var locks []*pebble.DB
	cache := pebble.NewCache(1 << 20)
	defer cache.Unref()
	defer func() {
		for _, db := range locks {
			resultErr = errors.Join(resultErr, db.Close())
		}
	}()
	for n, shard := range marker.Layout.Shards {
		if filepath.Dir(shard.Path) != source {
			return empty, errors.New("archive shard lies outside its source")
		}
		path := filepath.Join(root, filepath.Base(shard.Path))
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return empty, errors.New("archive shard must be an owned directory")
		}
		db, err := pebble.Open(path, &pebble.Options{ReadOnly: true, Cache: cache})
		if err != nil {
			return empty, err
		}
		locks = append(locks, db)
		next.Shards[n].Path = filepath.Join(target, filepath.Base(shard.Path))
	}
	current, err := ReadLayout(filepath.Join(root, "ownership.json"))
	if err != nil {
		return empty, err
	}
	currentJSON, _ := json.Marshal(current)
	originalJSON, _ := json.Marshal(marker.Layout)
	nextJSON, _ := json.Marshal(next)
	if string(currentJSON) != string(originalJSON) && string(currentJSON) != string(nextJSON) {
		return empty, errors.New("archive ownership changed")
	}
	if root == source {
		if raw, err := os.ReadFile(filepath.Join(source, "retirement.json")); err == nil {
			var previous closedArchiveMarker
			if json.Unmarshal(raw, &previous) != nil {
				return empty, errors.New("invalid archive marker")
			}
			expected, _ := json.Marshal(marker)
			actual, _ := json.Marshal(previous)
			if string(expected) != string(actual) {
				return empty, errors.New("conflicting archive operation")
			}
		} else if !os.IsNotExist(err) {
			return empty, err
		}
		raw, err := json.Marshal(marker)
		if err != nil {
			return empty, err
		}
		file, err := os.CreateTemp(source, ".retirement-*")
		if err != nil {
			return empty, err
		}
		name := file.Name()
		defer os.Remove(name)
		if _, err = file.Write(raw); err == nil {
			err = file.Sync()
		}
		err = errors.Join(err, file.Close())
		if err != nil {
			return empty, err
		}
		if err = os.Rename(name, filepath.Join(source, "retirement.json")); err != nil {
			return empty, err
		}
		dir, err := os.Open(source)
		if err != nil {
			return empty, err
		}
		err = errors.Join(dir.Sync(), dir.Close())
		if err != nil {
			return empty, err
		}
		if err = ctx.Err(); err != nil {
			return empty, err
		}
		if err = os.Rename(source, target); err != nil {
			return empty, err
		}
	}
	if err = WriteLayout(filepath.Join(target, "ownership.json"), next); err != nil {
		return empty, err
	}
	dir, err := os.Open(filepath.Dir(target))
	if err != nil {
		return empty, err
	}
	err = errors.Join(dir.Sync(), dir.Close())
	return next, err
}
