package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
)

func coldCheckpointFixture(t *testing.T) (*SpineStore, string, *protection.Policy) {
	t.Helper()
	root := t.TempDir()
	policy, err := protection.Open(filepath.Join(root, "protection.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { policy.Close() })
	path := filepath.Join(root, "spine")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.CommitEffects(context.Background(), NativeEffects{Identity: "base", AccountURLs: true, Edges: []report.URL{{URI: "http://checkpoint.test/changed"}, {URI: "http://checkpoint.test/unchanged"}}}); err != nil {
		s.Close()
		t.Fatal(err)
	}
	prepareColdFixture(t, s, path)
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	if s.cold == nil {
		s.Close()
		t.Fatal("base receipt cache did not load")
	}
	return s, path, policy
}

func mutateColdCheckpoint(t *testing.T, s *SpineStore) {
	t.Helper()
	if _, err := s.CommitEffects(context.Background(), NativeEffects{Identity: "changed", AccountURLs: true, Visited: []string{"http://checkpoint.test/changed"}, Edges: []report.URL{{URI: "http://checkpoint.test/new"}}}); err != nil {
		t.Fatal(err)
	}
}

func TestColdCheckpointReusesUnchangedBaseAndDefersChangedReceipts(t *testing.T) {
	s, path, policy := coldCheckpointFixture(t)
	mutateColdCheckpoint(t, s)
	before := s.syncCommits.Load()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s.syncCommits.Load() != before+1 {
		t.Fatal("dirty certificate did not share one synchronous primary commit")
	}
	info, err := os.Stat(filepath.Join(coldSnapshotRoot(path), "dirty.bin"))
	if err != nil || info.Size() != coldSnapshotReserve(4) {
		t.Fatal("checkpoint size depends on retained history", info, err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.cold == nil || s.cold.markedBits.Load() == 0 {
		t.Fatal("dirty bitmap did not load")
	}
	uri := "http://checkpoint.test/unchanged"
	row, found, usable := s.cold.receipt(nativeURLKey(uri), "checkpoint.test", uri)
	if !usable || !found || row.Responded {
		t.Fatal("unchanged positive receipt lost", found, usable, row)
	}
	for _, uri := range []string{"http://checkpoint.test/changed", "http://checkpoint.test/new"} {
		if _, _, usable := s.cold.receipt(nativeURLKey(uri), "checkpoint.test", uri); usable {
			t.Fatal("changed positive or negative receipt served from stale base")
		}
	}
	uri = "http://checkpoint.test/never-recorded"
	if _, found, usable := s.cold.receipt(nativeURLKey(uri), "checkpoint.test", uri); found || !usable {
		t.Fatal("unchanged complete negative certificate lost", found, usable)
	}
	if _, err = s.CommitEffects(context.Background(), NativeEffects{Identity: "verify-primary", AccountURLs: true, Visited: []string{"http://checkpoint.test/new"}}); err != nil {
		t.Fatal(err)
	}
	counts, err := s.readURLCounts(context.Background(), "")
	if err != nil || counts.Known != 3 || counts.Visited != 2 {
		t.Fatal("checkpoint changed authoritative accounting", counts, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	before = s.syncCommits.Load()
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if s.syncCommits.Load() != before {
		t.Fatal("unchanged restart rewrote a valid certificate")
	}
}

func TestColdCheckpointCorruptionFallsBackWithoutChangingPrimary(t *testing.T) {
	for _, mode := range []string{"missing", "short", "checksum", "symlink", "budget", "wrong-base", "version"} {
		t.Run(mode, func(t *testing.T) {
			s, path, policy := coldCheckpointFixture(t)
			mutateColdCheckpoint(t, s)
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(coldSnapshotRoot(path), "dirty.bin")
			switch mode {
			case "missing":
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
			case "short":
				if err := os.Truncate(file, 8); err != nil {
					t.Fatal(err)
				}
			case "checksum":
				f, err := os.OpenFile(file, os.O_RDWR, 0)
				if err != nil {
					t.Fatal(err)
				}
				var data [1]byte
				_, err = f.ReadAt(data[:], 0)
				data[0] ^= 1
				if err == nil {
					_, err = f.WriteAt(data[:], 0)
				}
				f.Close()
				if err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Rename(file, file+".original"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(file+".original", file); err != nil {
					t.Fatal(err)
				}
			default:
				// Change only the optional certificate using its owning store.
				s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
				if err != nil {
					t.Fatal(err)
				}
				raw, closer, err := s.db.Get(coldSnapshotSealKey)
				if err != nil {
					s.Close()
					t.Fatal(err)
				}
				var seal coldCheckpointSeal
				err = json.Unmarshal(raw, &seal)
				closer.Close()
				if err != nil {
					s.Close()
					t.Fatal(err)
				}
				switch mode {
				case "budget":
					seal.Words /= 2
				case "wrong-base":
					seal.BaseSeal = "another-base"
				case "version":
					seal.Version = 99
				}
				encoded, _ := json.Marshal(seal)
				err = s.submit(context.Background(), spineRequest{apply: func(_ *spineView, b *pebble.Batch) error { return b.Set(coldSnapshotSealKey, encoded, nil) }}).err
				s.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
			s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if s.cold != nil {
				t.Fatal("unverified checkpoint was reused", mode)
			}
			counts, err := s.readURLCounts(context.Background(), "")
			if err != nil || counts.Known != 3 || counts.Visited != 1 {
				t.Fatal("optional checkpoint corruption changed primary state", counts, err)
			}
		})
	}
}

func TestColdCheckpointSurvivesAbruptExit(t *testing.T) {
	if path := os.Getenv("DELVER_COLD_CRASH_PATH"); path != "" {
		policy, err := protection.Open(filepath.Join(filepath.Dir(path), "protection.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
		if err != nil || s.cold == nil {
			t.Fatal("child could not load clean checkpoint", err)
		}
		if os.Getenv("DELVER_COLD_CRASH_MUTATE") == "true" {
			if _, err := s.CommitEffects(context.Background(), NativeEffects{Identity: "crash-write", AccountURLs: true, Edges: []report.URL{{URI: "http://checkpoint.test/after-crash"}}}); err != nil {
				t.Fatal(err)
			}
		}
		os.Exit(0) // Deliberately skip every owner/file/policy clean-close hook.
	}
	for _, mutate := range []bool{false, true} {
		t.Run(fmt.Sprint(mutate), func(t *testing.T) {
			s, path, policy := coldCheckpointFixture(t)
			mutateColdCheckpoint(t, s)
			s.Close()
			policy.Close()
			program, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			command := exec.Command(program, "-test.run=^TestColdCheckpointSurvivesAbruptExit$", "-test.timeout=30s")
			command.Env = append(os.Environ(), "DELVER_COLD_CRASH_PATH="+path, fmt.Sprintf("DELVER_COLD_CRASH_MUTATE=%t", mutate))
			if out, err := command.CombinedOutput(); err != nil {
				t.Fatalf("controlled crash child failed: %v\n%s", err, out)
			}
			policy, err = protection.Open(filepath.Join(filepath.Dir(path), "protection.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer policy.Close()
			s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if (s.cold == nil) != mutate {
				t.Fatal("crash certificate did not follow the committed invalidation", mutate)
			}
			counts, err := s.readURLCounts(context.Background(), "")
			want := uint64(3)
			if mutate {
				want++
			}
			if err != nil || counts.Known != want || counts.Visited != 1 {
				t.Fatal("crash lost committed URL state", counts, err)
			}
		})
	}
}

func TestColdCheckpointPublicationFailureKeepsPrimaryAndRejectsCache(t *testing.T) {
	for _, mode := range []string{"rename", "commit", "erasing"} {
		t.Run(mode, func(t *testing.T) {
			s, path, policy := coldCheckpointFixture(t)
			mutateColdCheckpoint(t, s)
			switch mode {
			case "rename":
				if err := os.Mkdir(filepath.Join(coldSnapshotRoot(path), "dirty.bin"), 0700); err != nil {
					t.Fatal(err)
				}
			case "commit":
				s.commitBatch = func(*pebble.Batch) error { return errors.New("injected checkpoint commit failure") }
			case "erasing":
				if err := s.cold.markErasing(); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if mode != "erasing" && s.cold.failures.Load() == 0 {
				t.Fatal("optional checkpoint failure was not recorded")
			}
			s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if s.cold != nil {
				t.Fatal("uncommitted or physically erased cache reopened")
			}
			counts, err := s.readURLCounts(context.Background(), "")
			if err != nil || counts.Known != 3 || counts.Visited != 1 {
				t.Fatal("checkpoint failure lost primary state", counts, err)
			}
		})
	}
}
