package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

func TestEvidenceGroupRejectsOneReplayWithoutSuppressingPeers(t *testing.T) {
	ctx := context.Background()
	m, _ := NewManifest("pebble", strings.Repeat("b", 64), 2, 32<<20)
	m.DetectorFormat = 2
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err = l.EnableConcurrentEvidence(); err != nil {
		t.Fatal(err)
	}
	r := repetition.Default()
	r.Mode = "off"
	d, err := NewDetector(l, frontier.EvidenceAnalyzer{Repeated: r, Epoch: "epoch"}, checkedPolicy(t))
	if err != nil {
		t.Fatal(err)
	}
	prepare := func(id string) preparedNativeEvidence {
		t.Helper()
		c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "https://" + id + ".test/"}, Success: true, HTTPCode: 200}}
		p, err := d.prepareNativeEvidence(ctx, id, c, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	bad, good := prepare("bad-replay"), prepare("valid-peer")
	if _, err = d.accumulatePreparedEvidence(ctx, []preparedNativeEvidence{bad}); err != nil {
		t.Fatal(err)
	}
	bad.digest = "changed-payload"
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	requests := []*evidenceGroupRequest{
		{ctx: ctx, prepared: bad, result: make(chan evidenceGroupResult, 1)},
		{ctx: cancelled, prepared: prepare("cancelled-peer"), result: make(chan evidenceGroupResult, 1)},
		{ctx: ctx, prepared: good, result: make(chan evidenceGroupResult, 1)},
	}
	lane := &evidenceGroupLane{running: true, pending: append([]*evidenceGroupRequest(nil), requests...)}
	d.drainEvidenceGroups(lane)
	if result := <-requests[0].result; result.err == nil || !strings.Contains(result.err.Error(), "replay changed") {
		t.Fatal("changed replay accepted", result.err)
	}
	if result := <-requests[1].result; !errors.Is(result.err, context.Canceled) {
		t.Fatal("cancellation ignored", result.err)
	}
	if result := <-requests[2].result; result.err != nil {
		t.Fatal("valid peer suppressed", result.err)
	}
	if l.fenced.Load() || lane.running || len(lane.pending) != 0 {
		t.Fatal("group fallback leaked ownership")
	}
	if _, err = d.accumulatePreparedEvidence(ctx, []preparedNativeEvidence{good}); err != nil {
		t.Fatal("valid peer replay", err)
	}
}

type groupCommitGate struct{ *checkedBlockingCommit }

func (e *groupCommitGate) ReadView(ctx context.Context) (ReadView, error) {
	return e.Engine.(Snapshotter).ReadView(ctx)
}

func TestIndependentEvidenceGroupsDoNotShareAWriter(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m, _ := NewManifest("pebble", strings.Repeat("a", 64), 2, 32<<20)
	m.DetectorFormat = 2
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err = l.EnableConcurrentEvidence(); err != nil {
		t.Fatal(err)
	}
	r := repetition.Default()
	r.Mode = "off"
	d, err := NewDetector(l, frontier.EvidenceAnalyzer{Repeated: r, Epoch: "epoch"}, checkedPolicy(t))
	if err != nil {
		t.Fatal(err)
	}
	prepared := make([]preparedNativeEvidence, 2)
	for shard := 0; shard < 2; shard++ {
		for i := 0; ; i++ {
			host := fmt.Sprintf("independent-%d.test", i)
			owner, err := m.RouteCanonicalSite(host)
			if err != nil {
				t.Fatal(err)
			}
			if owner.Shard != shard {
				continue
			}
			c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "https://" + host + "/", Host: host}, Success: true, HTTPCode: 200}}
			prepared[shard], err = d.prepareNativeEvidence(ctx, fmt.Sprint(shard), c, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	gate := &groupCommitGate{&checkedBlockingCommit{Engine: l.shards[0].engine, entered: make(chan struct{}, 1), release: make(chan struct{})}}
	l.shards[0].engine = gate
	first := make(chan error, 1)
	go func() { _, err := d.coalescePreparedEvidence(ctx, prepared[0]); first <- err }()
	select {
	case <-gate.entered:
	case <-ctx.Done():
		close(gate.release)
		<-first
		t.Fatal("first group did not reach commit")
	}
	second := make(chan error, 1)
	go func() { _, err := d.coalescePreparedEvidence(ctx, prepared[1]); second <- err }()
	var independentErr error
	select {
	case independentErr = <-second:
	case <-ctx.Done():
		independentErr = ctx.Err()
	}
	close(gate.release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if independentErr != nil {
		t.Fatal("independent shard waited for unrelated group", independentErr)
	}
}

func TestEvidenceGroupsMatchSequentialFamiliesAndReplay(t *testing.T) {
	for _, engine := range []string{"badger", "pebble", "badger-versioned", "pebble-versioned", "badger-frame", "pebble-frame"} {
		t.Run(engine, func(t *testing.T) {
			ctx := context.Background()
			r, ts := repetition.Default(), trap.Default()
			legacy, err := frontier.OpenStore(frontier.StoreParams{Path: t.TempDir(), RepeatedPages: &r, Traps: &ts})
			if err != nil {
				t.Fatal(err)
			}
			defer legacy.Close()
			policy := checkedPolicy(t)
			legacy.SetProtection(policy)
			legacy.EnableEvidenceOwner()
			m, _ := NewManifest(strings.TrimSuffix(strings.TrimSuffix(engine, "-versioned"), "-frame"), strings.Repeat("a", 64), 4, 64<<20)
			m.DetectorFormat = 2
			l, err := Create(filepath.Join(t.TempDir(), "db"), m)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			if err = l.EnableConcurrentEvidence(); err != nil {
				t.Fatal(err)
			}
			if strings.HasSuffix(engine, "-frame") {
				if err = l.EnableRepeatedFrames(); err != nil {
					t.Fatal(err)
				}
			}
			if strings.HasSuffix(engine, "-versioned") {
				if err = l.EnableEvidenceReadVersions(); err != nil {
					t.Fatal(err)
				}
			}
			d, err := NewDetector(l, legacy.EvidenceConfiguration(), policy)
			if err != nil {
				t.Fatal(err)
			}
			observer, err := flow.New(ctx, t.Name(), flow.Default(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer observer.Close()
			l.observer.Store(observer)
			var all []preparedNativeEvidence
			for start := 0; start < 12; start += 4 {
				var group []preparedNativeEvidence
				for i := start; i < start+4; i++ {
					host := fmt.Sprintf("site-%d.test", i)
					uri := "https://" + host + "/"
					signature := make(trap.HashVector, 64)
					for j := range signature {
						signature[j] = uint64(j + 1)
					}
					o := trap.Observation{URI: uri, Site: host, Signature: signature, Tokens: 20, Links: 1, Patterns: []uint64{1, 2}, Targets: []uint64{uint64(i + 1)}, Destinations: []string{"destination.test"}, CrossSiteLinks: 1}
					o.Links = ts.MinimumLinks
					c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: uri, Host: host}, Success: true, HTTPCode: 200}, Features: map[string]interface{}{features.TextField: "harmless synthetic material covering astronomy literature music engineering history", features.AdversarialField: features.Adversarial{Structure: &o}}}
					links := features.URIs{"https://destination.test/page"}
					id := fmt.Sprint(i)
					if _, err = legacy.AccumulateEvidence(ctx, id, c, links, true); err != nil {
						t.Fatal(err)
					}
					p, err := d.prepareNativeEvidence(ctx, id, c, links, true)
					if err != nil {
						t.Fatal(err)
					}
					group = append(group, p)
				}
				if _, err = d.accumulatePreparedEvidence(ctx, group); err != nil {
					t.Fatal(err)
				}
				all = append(all, group...)
				for _, p := range all {
					_, want, err := legacy.EvidenceSource(ctx, p.uri)
					if err != nil {
						t.Fatal(err)
					}
					_, got, err := d.EvidenceSource(ctx, p.uri)
					if err != nil || got != want {
						t.Fatal("group classification differs", got, want, err)
					}
				}
				cursor := ""
				for {
					page, err := legacy.ReplayDetectorRecords(ctx, cursor, 128, func(string) bool { return false }, func(row frontier.ReplayDetectorRecord) error {
						if !strings.HasPrefix(row.Key, "repeated/family/") && !strings.HasPrefix(row.Key, "trap/family/") {
							return nil
						}
						return d.read(ctx, func(tx *evidenceTransaction) error {
							if strings.HasPrefix(row.Key, "repeated/") {
								var want, got repetition.FamilyState
								if err := json.Unmarshal(row.Value, &want); err != nil {
									return err
								}
								if err := tx.Read(row.Key, &got); err != nil {
									return err
								}
								if !reflect.DeepEqual(want, got) {
									return fmt.Errorf("group repeated state differs")
								}
							} else {
								var want, got trap.Family
								if err := json.Unmarshal(row.Value, &want); err != nil {
									return err
								}
								if err := tx.Read(row.Key, &got); err != nil {
									return err
								}
								if !reflect.DeepEqual(want, got) {
									return fmt.Errorf("group trap state differs")
								}
							}
							return nil
						})
					})
					if err != nil {
						t.Fatal(err)
					}
					if page.Complete {
						break
					}
					cursor = page.After
				}
				if _, err = d.accumulatePreparedEvidence(ctx, group); err != nil {
					t.Fatal("group replay", err)
				}
			}
			if got := observer.Snapshot().Counters["publication_analysis_group_batches"]; got != 3 {
				t.Fatal("group replay changed committed batch count", got)
			}
		})
	}
}
