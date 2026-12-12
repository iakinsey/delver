package frontiercodec

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
)

type frameReadWrites struct {
	Engine
	reads, written, commits uint64
}

func (e *frameReadWrites) Get(ctx context.Context, key []byte) ([]byte, error) {
	e.reads++
	return e.Engine.Get(ctx, key)
}
func (e *frameReadWrites) Commit(ctx context.Context, m []Mutation) error {
	if err := e.Engine.Commit(ctx, m); err != nil {
		return err
	}
	e.commits++
	for _, r := range m {
		e.written += uint64(len(r.Key) + len(r.Value))
	}
	return nil
}

// This screens complete family read/update/commit operations using protected
// captured metadata. It is not complete crawler throughput or live acceptance.
func BenchmarkCapturedRepeatedFrameReadUpdate(b *testing.B) {
	b.StopTimer()
	ctx := context.Background()
	policyPath := os.Getenv("DELVER_FRONTIERLAB_PROTECTION")
	if policyPath == "" {
		workspace, err := filepath.EvalSymlinks(os.Getenv("DELVER_FRONTIERLAB_WORKSPACE"))
		if err != nil || !strings.HasPrefix(workspace, "/var/lib/delver-experiments/") {
			b.Fatal("isolated closed workspace required", err)
		}
		policyPath = filepath.Join(workspace, "protection.sqlite")
	}
	policyPath, err := filepath.EvalSymlinks(policyPath)
	if err != nil || !strings.HasPrefix(policyPath, "/var/lib/delver-experiments/") {
		b.Fatal("isolated policy required", err)
	}
	policy, err := protection.Open(policyPath)
	if err != nil {
		b.Fatal(err)
	}
	defer policy.Close()
	if expected := os.Getenv("DELVER_FRONTIERLAB_POLICY_DIGEST"); expected != "" && policy.RecoveryPolicy().Digest != expected {
		b.Fatal("protection snapshot changed")
	}
	f, err := os.Open(os.Getenv("DELVER_FRONTIERLAB_FAMILIES"))
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	type item struct {
		Key   string
		Value json.RawMessage
		refs  []string
		epoch string
		next  int64
	}
	var families []item
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 65536), 2<<20)
	for scan.Scan() {
		var r item
		if err = json.Unmarshal(scan.Bytes(), &r); err != nil {
			b.Fatal(err)
		}
		if !strings.HasPrefix(r.Key, "repeated/family/") {
			b.Fatal("repeated families required")
		}
		var state repetition.FamilyState
		if err = json.Unmarshal(r.Value, &state); err != nil {
			b.Fatal(err)
		}
		if os.Getenv("DELVER_FRONTIERLAB_WINDOW_COHORT") == "large" && len(state.Evidence) < 50 {
			continue
		}
		if os.Getenv("DELVER_FRONTIERLAB_WINDOW_COHORT") == "small" && len(state.Evidence) >= 50 {
			continue
		}
		clean, err := policy.SanitizePayload(r.Value)
		if err != nil || !equalFamilyJSON(r.Value, clean) {
			b.Fatal("current policy invalidates family fixture", err)
		}
		r.refs, err = evidenceRecordReferences(frontier.ReplayDetectorRecord{Key: r.Key, Value: r.Value})
		if err != nil {
			b.Fatal(err)
		}
		r.epoch = state.Epoch
		r.next = state.Prototype.Timestamp
		for _, event := range state.Evidence {
			r.next = max(r.next, event.Timestamp)
		}
		families = append(families, r)
	}
	if err = scan.Err(); err != nil || len(families) == 0 || len(families) > 32 {
		b.Fatal("bounded captured family fixture required", len(families), err)
	}
	scratch := os.Getenv("DELVER_FRONTIERLAB_SCRATCH")
	if !strings.HasPrefix(scratch, "/var/lib/delver-experiments/") {
		b.Fatal("isolated scratch required")
	}
	path, err := os.MkdirTemp(scratch, "frame93-")
	if err != nil {
		b.Fatal(err)
	}
	defer os.RemoveAll(path)
	engine, err := openEngine("badger", filepath.Join(path, "db"), 16<<20)
	if err != nil {
		b.Fatal(err)
	}
	defer engine.Close()
	counted := &frameReadWrites{Engine: engine}
	legacy := FamilyParts{counted}
	compact := repeatedFramesStore{counted}
	typed := os.Getenv("DELVER_FRONTIERLAB_REPEATED_FRAME") == "1"
	load := func(ctx context.Context, key string) (repetition.FamilyState, string, error) {
		if typed {
			return compact.Load(ctx, key)
		}
		raw, digest, err := legacy.Load(ctx, key)
		if err != nil {
			return repetition.FamilyState{}, "", err
		}
		var state repetition.FamilyState
		err = json.Unmarshal(raw, &state)
		return state, digest, err
	}
	apply := func(ctx context.Context, key string, state repetition.FamilyState, expected, operation string) (string, error) {
		if typed {
			return compact.Apply(ctx, key, state, expected, operation)
		}
		raw, err := json.Marshal(state)
		if err != nil {
			return "", err
		}
		return legacy.Apply(ctx, key, raw, expected, operation)
	}
	for _, r := range families {
		var state repetition.FamilyState
		if err = json.Unmarshal(r.Value, &state); err != nil {
			b.Fatal(err)
		}
		if err = policy.GuardMany(r.refs, func() error { _, err := apply(ctx, r.Key, state, "", "initial"); return err }); err != nil {
			b.Fatal(err)
		}
		got, _, err := load(ctx, r.Key)
		if err != nil || !reflect.DeepEqual(state, got) {
			b.Fatal("captured conversion changed evidence", err)
		}
	}
	counted.reads, counted.written, counted.commits = 0, 0, 0
	settings := repetition.Default()
	expectedStates := map[string]repetition.FamilyState{}
	cpu := capturedFamilyCPU(b)
	started := time.Now()
	b.ResetTimer()
	b.StartTimer()
	for i := 0; i < b.N; i++ {
		r := &families[i%len(families)]
		if err = policy.GuardMany(r.refs, func() error {
			state, digest, err := load(ctx, r.Key)
			if err != nil {
				return err
			}
			profile := state.Prototype
			r.next++
			profile.Timestamp = r.next
			profile.QueuedAt = r.next
			profile.Event = fmt.Sprintf("window-screen/%d", i)
			next := repetition.ObserveFamily(state, profile, r.epoch, settings)
			expectedStates[r.Key] = next
			_, err = apply(ctx, r.Key, next, digest, profile.Event)
			return err
		}); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	elapsed := time.Since(started)
	usedCPU := capturedFamilyCPU(b) - cpu
	reads, written, commits := counted.reads, counted.written, counted.commits
	for _, r := range families {
		state, _, err := load(ctx, r.Key)
		if err != nil {
			b.Fatal(err)
		}
		if expected, ok := expectedStates[r.Key]; ok && !reflect.DeepEqual(expected, state) {
			b.Fatal("saved evidence differs from computed observation state")
		}
		expected := state
		expected.Evidence = append([]repetition.Evidence(nil), state.Evidence...)
		repetition.RetainEvidence(&expected, settings)
		if !reflect.DeepEqual(expected, state) {
			b.Fatal("window invariant changed")
		}
	}
	b.ReportMetric(float64(b.N)/elapsed.Seconds(), "updates/s")
	b.ReportMetric(usedCPU*1000/float64(b.N), "cpu_ms/update")
	b.ReportMetric(float64(reads)/float64(b.N), "reads/update")
	b.ReportMetric(float64(written)/float64(b.N), "written_bytes/update")
	b.ReportMetric(float64(commits)/float64(b.N), "commits/update")
	b.ReportAllocs()
}
