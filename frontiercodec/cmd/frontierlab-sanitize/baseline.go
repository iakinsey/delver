package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type verifiedSnapshot struct {
	Complete bool   `json:"complete"`
	Policy   string `json:"policy"`
	Tree     string `json:"tree_sha256"`
	Source   string `json:"source"`
	Files    int    `json:"files"`
	Bytes    int64  `json:"bytes"`
}

// Incremental cleanup is valid only for the exact CLOSED snapshot previously
// verified against the complete baseline policy. Every byte is checked before
// opening an owner. The ordinary full-policy path remains the default.
func verifiedDeltaMatcher(ctx context.Context, workspace, baselinePath, proofPath string, current protection.RecoveryPolicy) (*protection.Matcher, error) {
	var baseline protection.RecoveryPolicy
	var proof verifiedSnapshot
	if err := read(baselinePath, &baseline); err != nil {
		return nil, err
	}
	if err := baseline.Validate(); err != nil {
		return nil, err
	}
	if err := current.Validate(); err != nil {
		return nil, err
	}
	if err := read(proofPath, &proof); err != nil {
		return nil, err
	}
	if !proof.Complete || proof.Policy != baseline.Digest || proof.Tree == "" || proof.Source != workspace {
		return nil, errors.New("verified baseline does not bind this workspace and policy")
	}
	var files []string
	if err := filepath.WalkDir(workspace, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return errors.New("snapshot symlinks unsupported")
		}
		if !d.IsDir() {
			if !d.Type().IsRegular() {
				return errors.New("nonregular snapshot file")
			}
			files = append(files, path)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	sort.Slice(files, func(i, j int) bool {
		return strings.TrimPrefix(files[i], workspace) < strings.TrimPrefix(files[j], workspace)
	})
	tree := sha256.New()
	var total int64
	for _, path := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		file, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		before, err := file.Stat()
		if err != nil {
			file.Close()
			return nil, err
		}
		hash := sha256.New()
		n, err := io.Copy(hash, file)
		after, statErr := file.Stat()
		file.Close()
		if err != nil {
			return nil, err
		}
		if statErr != nil {
			return nil, statErr
		}
		if n != before.Size() || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
			return nil, errors.New("snapshot changed during proof verification")
		}
		relative, err := filepath.Rel(workspace, path)
		if err != nil {
			return nil, err
		}
		row, err := json.Marshal([]interface{}{filepath.ToSlash(relative), n, hex.EncodeToString(hash.Sum(nil))})
		if err != nil {
			return nil, err
		}
		tree.Write(row)
		tree.Write([]byte{'\n'})
		total += n
	}
	if len(files) != proof.Files || total != proof.Bytes || hex.EncodeToString(tree.Sum(nil)) != proof.Tree {
		return nil, errors.New("workspace differs from the verified baseline; full cleanup required")
	}
	entries, targets := policyAdditions(baseline, current)
	fmt.Fprintf(os.Stderr, "verified baseline: files=%d bytes=%d added_entries=%d added_targets=%d\n", len(files), total, len(entries), len(targets))
	return protection.NewMatcher(entries, targets), nil
}
func policyAdditions(base, next protection.RecoveryPolicy) ([]protection.Entry, []protection.Target) {
	oldEntries := map[protection.Entry]bool{}
	oldTargets := map[string]bool{}
	for _, v := range base.Entries {
		oldEntries[v] = true
	}
	for _, v := range base.Targets {
		oldTargets[v.Site] = true
	}
	var entries []protection.Entry
	var targets []protection.Target
	for _, v := range next.Entries {
		if !oldEntries[v] {
			entries = append(entries, v)
		}
	}
	for _, v := range next.Targets {
		if !oldTargets[v.Site] {
			targets = append(targets, v)
		}
	}
	return entries, targets
}
