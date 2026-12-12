package frontiercodec

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/site"
)

func TestKnownReferencesDoNotWaitForUnrelatedShardWriter(t *testing.T) {
	for _, kind := range []string{"badger", "pebble"} {
		t.Run(kind, func(t *testing.T) {
			m, _ := NewManifest(kind, strings.Repeat("a", 64), 1, 32<<20)
			l, err := Create(filepath.Join(t.TempDir(), "db"), m)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			ctx := context.Background()
			refs, err := l.InternReferences(ctx, []IdentityRef{identityFixture("https://known.example.org/page", 0)})
			if err != nil {
				t.Fatal(err)
			}
			held, release, writerDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			go func() {
				writerDone <- l.WithOwner(m.Owners[0], func(Engine) error { close(held); <-release; return nil })
			}()
			<-held
			defer func() {
				close(release)
				if err := <-writerDone; err != nil {
					t.Error(err)
				}
			}()
			result := make(chan error, 1)
			go func() {
				actual, err := l.InternReferences(ctx, refs)
				if err == nil && (len(actual) != 1 || actual[0] != refs[0]) {
					err = fmt.Errorf("committed identity changed: %v", actual)
				}
				result <- err
			}()
			select {
			case err := <-result:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("known reference joined an unrelated synchronous writer")
			}
		})
	}
}

func identityFixture(raw string, id int64) IdentityRef {
	return IdentityRef{ID: id, URI: raw, Origin: raw[:strings.Index(raw[8:], "/")+8], Site: site.Key(raw)}
}

func TestInternReferencesPreservesIDsWithoutAdmittingWork(t *testing.T) {
	for _, kind := range []string{"badger", "pebble", "sqlite"} {
		for _, shards := range []int{1, 2, 4, 8} {
			t.Run(fmt.Sprintf("%s/%d", kind, shards), func(t *testing.T) {
				m, _ := NewManifest(kind, strings.Repeat("a", 64), shards, 64<<20)
				path := filepath.Join(t.TempDir(), "db")
				l, err := Create(path, m)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { l.Close() }()
				ctx := context.Background()
				known := identityFixture("https://a.example.com/known", 1<<54+1)
				fresh := identityFixture("https://b.other.example/new", 0)
				resolved, err := l.InternReferences(ctx, []IdentityRef{known, fresh, fresh})
				if err != nil {
					t.Fatal(err)
				}
				if resolved[0].ID != known.ID || resolved[1].ID < int64(NewIDBase) || resolved[1].ID != resolved[2].ID {
					t.Fatal("identity/replay mismatch", resolved)
				}
				if count := internPendingCount(t, l); count != 0 {
					t.Fatal("interning admitted reference URLs", count)
				}
				if err = l.Close(); err != nil {
					t.Fatal(err)
				}
				l, err = Open(path)
				if err != nil {
					t.Fatal(err)
				}
				again, err := l.InternReferences(ctx, []IdentityRef{known, fresh})
				if err != nil || again[0].ID != resolved[0].ID || again[1].ID != resolved[1].ID {
					t.Fatal("restart reassigned identities", again, err)
				}
				owner, _ := m.RouteCanonicalSite(known.Site)
				err = l.WithOwner(owner, func(e Engine) error {
					rows := []Pending{{ID: known.ID, URI: known.URI, Origin: known.Origin, Site: known.Site, Generation: "g", Queued: true, Orders: map[string][]byte{"b": number(1)}, Payload: []byte(`{"state":"pending"}`)}}
					if s, ok := e.(*SQLite); ok {
						return s.ApplyNormalized(ctx, rows)
					}
					return (HotCold{e}).Apply(ctx, rows)
				})
				if err != nil {
					t.Fatal("reference identity could not become pending", err)
				}
				if count := internPendingCount(t, l); count != 1 {
					t.Fatal("reference promotion changed pending work", count)
				}
			})
		}
	}
}

func internPendingCount(t *testing.T, l *Lab) int {
	t.Helper()
	count := 0
	ctx := context.Background()
	for _, owner := range l.manifest.Owners {
		err := l.WithOwner(owner, func(e Engine) error {
			if s, ok := e.(*SQLite); ok {
				if err := s.PrepareNormalized(ctx); err != nil {
					return err
				}
				heads, err := s.Heads(ctx, 0, "b", 0, 128, func(string) bool { return true })
				count += len(heads)
				return err
			}
			heads, _, err := (HotCold{e}).HeadPage(ctx, 0, "b", nil, func(string) bool { return true })
			count += len(heads)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return count
}

func TestInternReferencesVerifyCollisionBucketsAndAtomicFailures(t *testing.T) {
	m, _ := NewManifest("pebble", strings.Repeat("a", 64), 1, 64<<20)
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ctx := context.Background()
	a := identityFixture("https://a.example.com/a", 7)
	b := identityFixture("https://a.example.com/b", 8)
	if _, err = l.InternReferences(ctx, []IdentityRef{a}); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal([]int64{a.ID})
	if err = l.Commit(ctx, m.Owners[0], []Mutation{{Record: Record{exactKey(b.URI), raw}}}); err != nil {
		t.Fatal(err)
	}
	resolved, err := l.InternReferences(ctx, []IdentityRef{b, a})
	if err != nil || resolved[0].ID != 8 || resolved[1].ID != 7 {
		t.Fatal("hash collision discarded/reassigned URL", resolved, err)
	}
	conflict := b
	conflict.ID = a.ID
	if _, err = l.InternReferences(ctx, []IdentityRef{a, conflict}); err == nil {
		t.Fatal("conflicting imported IDs accepted")
	}
	engine := l.shards[0].engine
	l.shards[0].engine = &faultFamilyEngine{Engine: engine, remaining: 1}
	failed := identityFixture("https://new.example.org/new", 0)
	if _, err = l.InternReferences(ctx, []IdentityRef{failed}); err == nil {
		t.Fatal("injected failure was not observed")
	}
	l.shards[0].engine = engine
	if _, _, err = lookupIdentity(ctx, engine, failed.URI); err != nil {
		t.Fatal(err)
	}
	id, _, err := lookupIdentity(ctx, engine, failed.URI)
	if err != nil || id != 0 {
		t.Fatal("failed commit exposed a partial identity", id, err)
	}
	resolved, err = l.InternReferences(ctx, []IdentityRef{failed})
	if err != nil || resolved[0].ID < int64(NewIDBase) {
		t.Fatal("failed preparation not replayable", resolved, err)
	}
}

func TestInternUnknownIDHintDoesNotWaitForWriterForExistingURLs(t *testing.T) {
	ctx := context.Background()
	m, err := NewManifest("badger", strings.Repeat("d", 64), 1, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	refs := []IdentityRef{{URI: "https://existing.test/page", Origin: "https://existing.test", Site: "existing.test"}}
	saved, err := l.InternReferences(ctx, refs)
	if err != nil {
		t.Fatal(err)
	}
	l.shards[0].write.Lock()
	done := make(chan error, 1)
	go func() {
		got, err := l.InternReferences(ctx, refs)
		if err == nil && (len(got) != 1 || got[0] != saved[0]) {
			err = fmt.Errorf("existing identity changed: %v", got)
		}
		done <- err
	}()
	select {
	case err := <-done:
		l.shards[0].write.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		l.shards[0].write.Unlock()
		<-done
		t.Fatal("read-only reference resolution waited for unrelated writer")
	}
	known, missing, err := l.partitionReferences(ctx, m.Owners[0], append(refs, IdentityRef{URI: "https://new.test/page", Origin: "https://new.test", Site: "new.test"}))
	if err != nil || len(known) != 1 || known[0] != saved[0] || len(missing) != 1 || missing[0].ID != 0 {
		t.Fatal(known, missing, err)
	}
}
