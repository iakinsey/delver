package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
)

func TestCompactFamilyRemovalBoundedAndResumesDeletedCursor(t *testing.T) {
	ctx := context.Background()
	key := "trap/family/selected"
	jobKey := []byte("native/family-cleanup/" + familyHash([]byte(key)))
	job, _ := json.Marshal(familyCleanup{Key: key})
	reader := codecScopeReader{string(jobKey): job}
	directory := familyDirectoryKey(key)
	reader[string(directory)], _ = json.Marshal(key)
	for i := 0; i < 305; i++ {
		reader[fmt.Sprintf("%spart/%04d", familyPrefix(key), i)] = []byte("synthetic metadata")
	}
	for i := 0; i < 200; i++ {
		reader[fmt.Sprintf("%s%04d", familyRetiredPrefix(key), i)] = []byte("synthetic retired references")
	}
	unrelated := familyPrefix("trap/family/unrelated") + "part/preserved"
	reader[unrelated] = []byte("unrelated metadata")
	passes := 0
	for {
		before := len(reader)
		pass, err := PrepareCompactFamilyRemovalPass(ctx, reader, jobKey)
		if err != nil {
			t.Fatal(err)
		}
		if len(reader) != before {
			t.Fatal("preparation mutated the reader")
		}
		if len(pass.Mutations) > 128 || pass.Scanned > 127 {
			t.Fatal("unbounded removal pass", len(pass.Mutations), pass.Scanned)
		}
		// A failed transaction leaves both records and cursor unchanged.
		retry, err := PrepareCompactFamilyRemovalPass(ctx, reader, jobKey)
		if err != nil || !reflect.DeepEqual(pass, retry) {
			t.Fatal("retry changed its durable target", err)
		}
		for _, row := range pass.Mutations {
			if row.Delete {
				delete(reader, string(row.Key))
			} else {
				reader[string(row.Key)] = bytes.Clone(row.Value)
			}
		}
		// Drop process-local objects between every pass. Only the stored job
		// retains progress; its seek key has already been physically deleted.
		reopened := codecScopeReader{}
		for key, raw := range reader {
			reopened[key] = bytes.Clone(raw)
		}
		reader = reopened
		passes++
		if pass.Complete {
			break
		}
		if passes > 20 {
			t.Fatal("cleanup did not advance")
		}
	}
	if passes < 5 || len(reader) != 1 || string(reader[unrelated]) != "unrelated metadata" {
		t.Fatal("target removal changed unrelated state", passes, reader)
	}
	replay, err := PrepareCompactFamilyRemovalPass(ctx, reader, jobKey)
	if err != nil || !replay.Complete || len(replay.Mutations) != 0 {
		t.Fatal("completed cleanup was not idempotent", replay, err)
	}
}

func TestCompactFamilyRemovalRejectsInvalidTargetAndCursor(t *testing.T) {
	key := "repeated/family/selected"
	jobKey := []byte("native/family-cleanup/" + familyHash([]byte(key)))
	for _, job := range []familyCleanup{{Key: "trap/family/other"}, {Key: key, Phase: 3}, {Key: key, After: "family/unrelated/part/a"}} {
		raw, _ := json.Marshal(job)
		reader := codecScopeReader{string(jobKey): raw}
		pass, err := PrepareCompactFamilyRemovalPass(context.Background(), reader, jobKey)
		if err == nil || len(pass.Mutations) != 0 {
			t.Fatal("invalid target produced mutations", job, err)
		}
	}
	if _, err := PrepareCompactFamilyRemovalPass(context.Background(), codecScopeReader{}, []byte("unknown")); err == nil {
		t.Fatal("unknown missing job reported complete")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := PrepareCompactFamilyRemovalPass(ctx, codecScopeReader{}, jobKey); err == nil {
		t.Fatal("cancelled cleanup accepted")
	}
	if _, err := PrepareCompactFamilyRemovalPass(context.Background(), nil, jobKey); err == nil {
		t.Fatal("missing snapshot accepted")
	}
}
