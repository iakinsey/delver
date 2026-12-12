package frontiercodec

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
)

func repeatedFrameFixture() repetition.FamilyState {
	f := repetition.FamilyState{Bucket: "bucket", Family: repetition.Family{Representative: "https://site.test/a", ID: "family", Sites: 1<<54 + 7, SupportSites: 3, Epoch: "epoch", Confirmed: true, Exempt: true, Observations: 1, Measurements: repetition.Measurement{Structure: .95, Text: .85, Destinations: .8}}, Prototype: repetition.Profile{RequestedURI: "https://redirect.test/", URI: "https://site.test/a", Site: "site.test", Event: "event", Timestamp: math.MaxInt64 - 1, QueuedAt: math.MinInt64 + 1, Structure: []uint64{0, 1, 1<<54 + 3, math.MaxUint64}, Text: []uint64{}, Destinations: nil}, Evidence: []repetition.Evidence{{Site: "site.test", Observation: repetition.Observation{URI: "https://site.test/a", Reason: "synthetic", Eligible: true, Event: "e", Family: "family", Timestamp: 1, QueuedAt: 2}}}}
	return f
}
func TestRepeatedFramePreservesEveryFieldAndInteger(t *testing.T) {
	for _, empty := range []int{0, 1, 2} {
		f := repeatedFrameFixture()
		if empty == 1 {
			f.Evidence = nil
		} else if empty == 2 {
			f.Evidence = []repetition.Evidence{}
		}
		raw, err := encodeRepeatedFrame(f)
		if err != nil {
			t.Fatal(err)
		}
		got, err := decodeRepeatedFrame(raw)
		if err != nil || !reflect.DeepEqual(f, got) {
			t.Fatal("frame changed retained evidence", err)
		}
		before, _ := json.Marshal(f)
		after, _ := json.Marshal(got)
		if string(before) != string(after) {
			t.Fatal("JSON reverse projection changed")
		}
		for n := 0; n < len(raw); n++ {
			if _, err = decodeRepeatedFrame(raw[:n]); err == nil {
				t.Fatal("truncated frame accepted", n)
			}
		}
		corrupt := append([]byte(nil), raw...)
		corrupt[9] ^= 1
		if _, err = decodeRepeatedFrame(corrupt); err == nil {
			t.Fatal("corrupt frame accepted")
		}
	}
}
func TestRepeatedFrameSlidingWindowsMatchExistingReducer(t *testing.T) {
	for _, kind := range []string{"badger", "pebble"} {
		t.Run(kind, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "db")
			m, _ := NewManifest(kind, strings.Repeat("a", 64), 1, 32<<20)
			l, err := Create(root, m)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			expected := repeatedFrameFixture()
			expected.Evidence = nil
			digest := ""
			ctx := context.Background()
			settings := repetition.Default()
			for i := 0; i < 240; i++ {
				p := expected.Prototype
				p.Site = fmt.Sprintf("site-%d.test", i%7)
				p.URI = "https://" + p.Site + "/page"
				p.Event = fmt.Sprint(i)
				p.Timestamp = int64(i % 47)
				p.QueuedAt = int64(i % 5)
				if i > 0 {
					var got repetition.FamilyState
					err = l.WithOwner(m.Owners[0], func(e Engine) error {
						var err error
						got, _, err = (repeatedFramesStore{e}).Load(ctx, "family")
						return err
					})
					if err != nil || !reflect.DeepEqual(expected, got) {
						t.Fatal("stored predecessor changed", i, err)
					}
				}
				expected = repetition.ObserveFamily(expected, p, "same-epoch", settings)
				err = l.WithOwner(m.Owners[0], func(e Engine) error {
					s := repeatedFramesStore{e}
					var err error
					digest, err = s.Apply(ctx, "family", expected, digest, fmt.Sprint(i))
					if err != nil {
						return err
					}
					replay, err := s.Apply(ctx, "family", expected, "", fmt.Sprint(i))
					if err == nil && replay != digest {
						t.Fatal("replay changed digest")
					}
					return err
				})
				if err != nil {
					t.Fatal(i, err)
				}
			}
			if err = l.Close(); err != nil {
				t.Fatal(err)
			}
			l, err = Open(root)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { l.Close() })
			if err = l.WithOwner(l.manifest.Owners[0], func(e Engine) error {
				got, _, err := (repeatedFramesStore{e}).Load(ctx, "family")
				if err == nil && !reflect.DeepEqual(expected, got) {
					t.Fatal("restart changed family")
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func FuzzRepeatedFrameDecode(f *testing.F) {
	raw, _ := encodeRepeatedFrame(repeatedFrameFixture())
	f.Add(raw)
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 2<<20 {
			t.Skip()
		}
		got, err := decodeRepeatedFrame(raw)
		if err == nil {
			encoded, err := encodeRepeatedFrame(got)
			if err != nil {
				t.Fatal(err)
			}
			again, err := decodeRepeatedFrame(encoded)
			if err != nil || !reflect.DeepEqual(got, again) {
				t.Fatal("noncanonical frame roundtrip", err)
			}
		}
	})
}

func TestRepeatedFrameReferenceFenceMatchesJSON(t *testing.T) {
	f := repeatedFrameFixture()
	f.Bucket = "bucket.test"
	f.ID = "https://id.test/a"
	f.Epoch = "error https://epoch.test/a"
	f.Prototype.Event = "192.0.2.1"
	f.Evidence[0].Reason = "error https://reason.test/a)."
	f.Evidence[0].Event = "event.test"
	f.Evidence[0].Family = "https://family.test/"
	collect := func() (map[string]bool, func(string) bool) {
		m := map[string]bool{}
		return m, func(raw string) bool {
			if uri, err := protection.NormalizeDestination(raw); err == nil {
				m[uri] = true
			}
			return false
		}
	}
	expected, add := collect()
	raw, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = protection.SanitizeJSON(raw, add); err != nil {
		t.Fatal(err)
	}
	actual, add := collect()
	repeatedFrameReferences(f, add)
	if !reflect.DeepEqual(expected, actual) {
		t.Fatal("binary frame weakened/differed from JSON write references", expected, actual)
	}
}
func TestRepeatedFrameConvertsAndSupportsAdministrativeRewrite(t *testing.T) {
	m, _ := NewManifest("badger", strings.Repeat("a", 64), 1, 32<<20)
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ctx := context.Background()
	f := repeatedFrameFixture()
	raw, _ := json.Marshal(f)
	err = l.WithOwner(m.Owners[0], func(e Engine) error {
		legacy := FamilyParts{e}
		old, err := legacy.Apply(ctx, "repeated/family/test", raw, "", "legacy")
		if err != nil {
			return err
		}
		digest, err := (repeatedFramesStore{e}).Apply(ctx, "repeated/family/test", f, old, "convert")
		if err != nil {
			return err
		}
		got, loaded, err := legacy.Load(ctx, "repeated/family/test")
		if err != nil {
			return err
		}
		if loaded != digest || !equalFamilyJSON(raw, got) {
			t.Fatal("legacy administrative read changed after conversion")
		}
		f.Exempt = false
		raw, _ = json.Marshal(f)
		digest, err = legacy.Apply(ctx, "repeated/family/test", raw, digest, "administrative")
		if err != nil {
			return err
		}
		got, loaded, err = legacy.Load(ctx, "repeated/family/test")
		if err != nil {
			return err
		}
		if loaded != digest || !equalFamilyJSON(raw, got) {
			t.Fatal("JSON administrative rewrite lost framed fields")
		}
		for i := 0; i < 20; i++ {
			n, err := legacy.Collect(ctx, "repeated/family/test")
			if err != nil {
				return err
			}
			if n == 0 {
				break
			}
		}
		got, _, err = legacy.Load(ctx, "repeated/family/test")
		if err == nil && !equalFamilyJSON(raw, got) {
			t.Fatal("retiring legacy parts damaged frame")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
