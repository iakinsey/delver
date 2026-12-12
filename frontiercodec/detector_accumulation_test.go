package frontiercodec

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

func TestNativeDetectorDeliveryMatchesLegacyAndReplay(t *testing.T) {
	for _, engine := range []string{"pebble", "badger"} {
		t.Run(engine, func(t *testing.T) { nativeDetectorDeliveryMatchesLegacyAndReplay(t, engine, false) })
	}
}

func nativeDetectorDeliveryMatchesLegacyAndReplay(t *testing.T, engine string, concurrent bool) {
	for _, mode := range []string{"off", "observe", "deprioritize"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			settings, ts := repetition.Default(), trap.Default()
			settings.Mode = mode
			legacy, err := frontier.OpenStore(frontier.StoreParams{Path: t.TempDir(), RepeatedPages: &settings, Traps: &ts})
			if err != nil {
				t.Fatal(err)
			}
			defer legacy.Close()
			policy := checkedPolicy(t)
			legacy.SetProtection(policy)
			legacy.EnableEvidenceOwner()
			m, _ := NewManifest(engine, strings.Repeat("d", 64), 4, 64<<20)
			if concurrent {
				m.DetectorFormat = 2
			}
			root := filepath.Join(t.TempDir(), "db")
			l, err := Create(root, m)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { l.Close() }()
			if concurrent {
				if err = l.EnableConcurrentEvidence(); err != nil {
					t.Fatal(err)
				}
			}
			d, err := NewDetector(l, legacy.EvidenceConfiguration(), policy)
			if err != nil {
				t.Fatal(err)
			}
			compact := codecScopeReader{}
			compactID := int64(9007199254740993)
			compactCallbacks := EvidenceCallbacks{AllocateSourceID: func(string, string) (int64, error) { compactID++; return compactID, nil }, MarkRouting: func() error { return nil }, Project: func(repetition.Update) error { return nil }}
			for i := 0; i < 12; i++ {
				host := fmt.Sprintf("site-%d.test", i)
				uri := "http://" + host + "/"
				signature := make(trap.HashVector, 64)
				for j := range signature {
					signature[j] = uint64(j + 1)
				}
				o := trap.Observation{URI: uri, Site: host, Signature: signature, Tokens: 20, Links: 1, Patterns: []uint64{1, 2}, Targets: []uint64{uint64(i + 1)}, Destinations: []string{"destination.test"}, CrossSiteLinks: 1}
				c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: uri, Host: host}, Success: true, HTTPCode: 200}, Features: map[string]interface{}{features.TextField: "harmless synthetic material covering astronomy literature music engineering history", features.AdversarialField: features.Adversarial{Structure: &o}}}
				links := features.URIs{"http://destination.test/page"}
				id := fmt.Sprint(i)
				want, err := legacy.AccumulateEvidence(ctx, id, c, links, true)
				if err != nil {
					t.Fatal(err)
				}
				got, err := d.AccumulateEvidence(ctx, id, c, links, true)
				if err != nil || got != want {
					t.Fatal("gateway classification changed", i, want, got, err)
				}
				_, wantRepeated, err := legacy.EvidenceSource(ctx, uri)
				if err != nil {
					t.Fatal(err)
				}
				_, gotRepeated, err := d.EvidenceSource(ctx, uri)
				if err != nil || gotRepeated != wantRepeated {
					t.Fatal("source classification changed", i, wantRepeated, gotRepeated, err)
				}
				prepared, err := PrepareCompactAnalysis(ctx, compact, legacy.EvidenceConfiguration(), policy, id, c, links, true, compactCallbacks)
				if err != nil || prepared.GatewayBlocked != want {
					t.Fatal("compact gateway classification changed", i, want, prepared.GatewayBlocked, err)
				}
				for _, row := range prepared.Mutations {
					if row.Delete {
						delete(compact, string(row.Key))
					} else {
						compact[string(row.Key)] = bytes.Clone(row.Value)
					}
				}
				if mode != "off" {
					tx := newEvidenceTransaction(ctx, evidenceCodecReader{compact}, "inspect-compact")
					tx.frames = true
					lookup := legacy.EvidenceConfiguration().NewClassifier(tx)
					reference, err := lookup.Reference(uri)
					if err != nil {
						t.Fatal(err)
					}
					var repeated bool
					if mode == "deprioritize" && reference != 0 {
						repeated, err = lookup.Source(reference)
					}
					if err != nil || repeated != wantRepeated {
						t.Fatal("compact source classification changed", i, wantRepeated, repeated, err)
					}
				}
				replay, err := PrepareCompactAnalysis(ctx, compact, legacy.EvidenceConfiguration(), policy, id, c, links, true, compactCallbacks)
				if err != nil || replay.GatewayBlocked != want || replay.Changed || len(replay.Mutations) != 0 {
					t.Fatal("compact replay changed delivery", i, err)
				}
				got, err = d.AccumulateEvidence(ctx, id, c, links, true)
				if err != nil || got != want {
					t.Fatal("delivery replay", err)
				}
				if i == 5 {
					if err = l.Close(); err != nil {
						t.Fatal(err)
					}
					l, err = Open(root)
					if err != nil {
						t.Fatal(err)
					}
					if concurrent {
						if err = l.EnableConcurrentEvidence(); err != nil {
							t.Fatal(err)
						}
					}
					d, err = NewDetector(l, legacy.EvidenceConfiguration(), policy)
					if err != nil {
						t.Fatal(err)
					}
				}
			}
		})
	}
}

func TestConcurrentNativeDetectorDeliveryMatchesLegacyAndReplay(t *testing.T) {
	for _, engine := range []string{"badger", "pebble"} {
		t.Run(engine, func(t *testing.T) { nativeDetectorDeliveryMatchesLegacyAndReplay(t, engine, true) })
	}
}
