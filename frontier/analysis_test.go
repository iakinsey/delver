package frontier

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

type nativeAnalysisAccumulator interface {
	AccumulateAnalysis(context.Context, string, message.CompositeAnalysis, features.URIs) (bool, error)
}

// Run once against frozen pre-refactor files and once against the new shared
// transaction helpers. Only canonical metadata digests leave the fixture.
func TestAnalysisSequentialOracle(t *testing.T) {
	output := os.Getenv("DELVER_ANALYSIS_ORACLE_OUT")
	if output == "" {
		t.Skip("set DELVER_ANALYSIS_ORACLE_OUT for the frozen-code oracle")
	}
	var hashes []string
	for _, mode := range []string{"off", "observe", "deprioritize"} {
		s := analysisFixture(t, mode)
		for i := 0; i < 24; i++ {
			c, links := analysisMessage(t, s, fmt.Sprintf("source-%02d.test", i), 1, i < 8)
			c.Header = map[string][]string{"Content-Type": {"text/html"}}
			c.ContentMD5 = fmt.Sprintf("%032x", i+1)
			c.ElapsedTimeMs = 50
			if i >= 16 && i < 20 {
				c.Success, c.HTTPCode, c.Retryable, c.FailureClass = false, 503, true, "server_error"
			} else if i >= 20 {
				c.Success, c.HTTPCode, c.Retryable, c.FailureClass = false, 0, true, "excluded"
			}
			_, err := sequentialAnalysis(s, context.Background(), fmt.Sprint(i), c, links)
			require.NoError(t, err)
			state := analysisLogicalState(t, s)
			keys := make([]string, 0, len(state))
			for key := range state {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			digest := sha256.New()
			for _, key := range keys {
				digestPart(digest, []byte(key))
				digestPart(digest, []byte(state[key]))
			}
			hashes = append(hashes, hex.EncodeToString(digest.Sum(nil)))
		}
	}
	raw, err := json.MarshalIndent(hashes, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(output, raw, 0600))
}

func waitAnalysisPreparation(t testing.TB, s *Store) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if !s.trapMu.TryLock() {
			return
		}
		s.trapMu.Unlock()
		time.Sleep(time.Millisecond)
	}
	t.Fatal("analysis did not enter preparation")
}

func TestNativeAnalysisReleasesObservationOrderBeforeRefreshingReadView(t *testing.T) {
	s := analysisFixture(t, "deprioritize")
	c, links := analysisMessage(t, s, "source.test", 1, false)
	// Delay only read-view publication, after the durable observation commit.
	// A following observation must not wait for this unrelated view mutex.
	s.originViews.mu.Lock()
	locked := true
	defer func() {
		if locked {
			s.originViews.mu.Unlock()
		}
	}()
	done := make(chan error, 1)
	go func() {
		_, err := s.AccumulateAnalysis(context.Background(), "delivery", c, links)
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	released := false
	for time.Now().Before(deadline) {
		committed := false
		err := s.db.View(func(tx *badger.Txn) error {
			var current Candidate
			if err := s.readCandidate(tx, c.URI, &current); err != nil {
				return err
			}
			committed = current.Terminal != 0
			return nil
		})
		require.NoError(t, err)
		if committed && s.trapMu.TryLock() {
			s.trapMu.Unlock()
			released = true
			break
		}
		time.Sleep(time.Millisecond)
	}
	s.originViews.mu.Unlock()
	locked = false
	require.NoError(t, <-done)
	require.True(t, released, "committed observation retained its ordering lock while publishing the read view")
}

func TestNativeAnalysisCancellationBeforeCommit(t *testing.T) {
	s := analysisFixture(t, "deprioritize")
	c, links := analysisMessage(t, s, "source.test", 1, false)
	native := interface{}(s).(nativeAnalysisAccumulator)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	version := s.db.MaxVersion()
	s.mu.Lock()
	locked := true
	defer func() {
		if locked {
			s.mu.Unlock()
		}
	}()
	done := make(chan error, 1)
	go func() { _, err := native.AccumulateAnalysis(ctx, "delivery", c, links); done <- err }()
	waitAnalysisPreparation(t, s)
	cancel()
	s.mu.Unlock()
	locked = false
	require.ErrorIs(t, <-done, context.Canceled)
	require.Equal(t, version, s.db.MaxVersion())
	_, err := native.AccumulateAnalysis(context.Background(), "delivery", c, links)
	require.NoError(t, err)
}

func TestNativeAnalysisLateBlockJoinsPurgeFence(t *testing.T) {
	s := analysisFixture(t, "deprioritize")
	policy, err := protection.Open(t.TempDir() + "/protection.sqlite")
	require.NoError(t, err)
	defer policy.Close()
	s.SetProtection(policy)
	c, links := analysisMessage(t, s, "source.test", 1, false)
	native := interface{}(s).(nativeAnalysisAccumulator)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.mu.Lock()
	locked := true
	defer func() {
		if locked {
			s.mu.Unlock()
		}
	}()
	done := make(chan error, 1)
	go func() { _, err := native.AccumulateAnalysis(ctx, "delivery", c, links); done <- err }()
	waitAnalysisPreparation(t, s)
	require.NoError(t, policy.Update(policy.Configuration().Revision, []protection.List{{ID: "test", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []protection.Entry{{Value: "source.test", Domain: true}}}}, policy.Configuration().Rules))
	match := protection.NewMatcher(nil, []protection.Target{{Site: "source.test"}}).Matches
	cleaned := make(chan error, 1)
	go func() {
		if err := policy.WaitWrites(ctx); err != nil {
			cleaned <- err
			return
		}
		cleaned <- s.PurgeMatching(ctx, match)
	}()
	s.mu.Unlock()
	locked = false
	err = <-done
	require.True(t, err == nil || errors.Is(err, protection.ErrBlocked), "%v", err)
	require.NoError(t, <-cleaned)
	require.NoError(t, s.VerifyNoMatches(ctx, match))
	_, err = native.AccumulateAnalysis(ctx, "delivery", c, links)
	require.ErrorIs(t, err, protection.ErrBlocked)
	require.NoError(t, s.VerifyNoMatches(ctx, match))
}

func TestNativeAnalysisProgressesDuringContinuousAdmission(t *testing.T) {
	s := analysisFixture(t, "observe")
	for i := 0; i < 100; i++ {
		c, links := repeatedFixture(fmt.Sprintf("prior-%d.test", i), repeatedBody(fmt.Sprint(i)), 1)
		require.NoError(t, s.AnalyzeRepeated(context.Background(), fmt.Sprint(i), c, links, 0))
	}
	c, links := analysisMessage(t, s, "source.test", 1, false)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	stopped := make(chan struct{})
	var admissions atomic.Int64
	go func() {
		defer close(stopped)
		for i := 0; ctx.Err() == nil; i++ {
			if err := s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://new-%d.test/page", i)}); err != nil {
				return
			}
			admissions.Add(1)
		}
	}()
	native, ok := interface{}(s).(nativeAnalysisAccumulator)
	require.True(t, ok)
	_, err := native.AccumulateAnalysis(ctx, "delivery", c, links)
	cancel()
	<-stopped
	t.Logf("concurrent admissions: %d", admissions.Load())
	require.NoError(t, err, "new discovery traffic must not starve completed deliveries")
	counts, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 1, counts["terminal_outcomes"])
	require.EqualValues(t, admissions.Load(), counts["pending_and_active"])
}

func analysisFixture(t testing.TB, mode string) *Store {
	t.Helper()
	settings, traps := repetition.Default(), trap.Default()
	settings.Mode = mode
	s, err := OpenStore(StoreParams{Path: t.TempDir(), RepeatedPages: &settings, Traps: &traps})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	s.clock = func() time.Time { return time.Unix(1796300000, 0) }
	activateOriginFixture(t, s)
	return s
}

func analysisMessage(t testing.TB, s *Store, host string, event int, gateway bool) (message.CompositeAnalysis, features.URIs) {
	t.Helper()
	c, links := repeatedFixture(host, repeatedBody("harmless synthetic shared content"), event)
	require.NoError(t, s.Admit(context.Background(), c.FetcherRequest))
	require.NoError(t, s.db.View(func(tx *badger.Txn) error {
		var candidate Candidate
		require.NoError(t, s.readCandidate(tx, c.URI, &candidate))
		c.FetcherRequest = candidate.Request
		return nil
	}))
	var a features.Adversarial
	require.NoError(t, c.Load(features.AdversarialField, &a))
	a.Structure.Links = len(links)
	a.Structure.Patterns = []uint64{1, 2, 3}
	a.Structure.Targets = []uint64{uint64(event + 1), uint64(event + 2)}
	a.Structure.Destinations = []string{"destination.test"}
	a.Structure.CrossSiteLinks = 1
	c.Features[features.AdversarialField] = a
	if gateway {
		links = []string{"http://destination.test/page"}
	}
	return c, links
}

func sequentialAnalysis(s *Store, ctx context.Context, id string, c message.CompositeAnalysis, links features.URIs) (bool, error) {
	if err := s.OutcomeAnalysis(ctx, id, c, links); err != nil {
		return false, err
	}
	blocked, err := s.ObserveGateway(ctx, c, links)
	if err != nil {
		return false, err
	}
	var a features.Adversarial
	if c.LoadPermissive(features.AdversarialField, &a) && a.Structure != nil {
		_, err = s.ObserveTrap(ctx, *a.Structure)
	}
	return blocked, err
}

func analysisLogicalState(t testing.TB, s *Store) map[string]string {
	t.Helper()
	result := map[string]string{}
	var scrub func(interface{})
	scrub = func(v interface{}) {
		switch x := v.(type) {
		case map[string]interface{}:
			// These fields use the real observation clock in the existing APIs.
			delete(x, "last_live")
			delete(x, "at")
			for _, v := range x {
				scrub(v)
			}
		case []interface{}:
			for _, v := range x {
				scrub(v)
			}
		}
	}
	require.NoError(t, s.db.View(func(tx *badger.Txn) error {
		it := tx.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			key := string(it.Item().Key())
			raw, err := it.Item().ValueCopy(nil)
			require.NoError(t, err)
			plain, err := decodeStored(key, raw)
			require.NoError(t, err)
			var value interface{}
			decoder := json.NewDecoder(bytes.NewReader(plain))
			decoder.UseNumber()
			if decoder.Decode(&value) == nil {
				scrub(value)
				plain, err = json.Marshal(value)
				require.NoError(t, err)
			}
			result[key] = string(plain)
		}
		return nil
	}))
	return result
}

func TestNativeAnalysisMatchesSequentialStateAndReplay(t *testing.T) {
	for _, mode := range []string{"off", "observe", "deprioritize"} {
		for _, gateway := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/gateway=%v", mode, gateway), func(t *testing.T) {
				ctx := context.Background()
				before, after := analysisFixture(t, mode), analysisFixture(t, mode)
				native, ok := interface{}(after).(nativeAnalysisAccumulator)
				require.True(t, ok)
				for i := 0; i < 8; i++ {
					host := fmt.Sprintf("site-%d.test", i)
					c, links := analysisMessage(t, before, host, 1, gateway)
					other, _ := analysisMessage(t, after, host, 1, gateway)
					require.Equal(t, c, other)
					want, err := sequentialAnalysis(before, ctx, host, c, links)
					require.NoError(t, err)
					got, err := native.AccumulateAnalysis(ctx, host, other, links)
					require.NoError(t, err)
					require.Equal(t, want, got)
					require.Equal(t, analysisLogicalState(t, before), analysisLogicalState(t, after))
					// Existing delivery replay semantics remain identical, including
					// partial legacy deliveries whose outcome already committed.
					want, err = sequentialAnalysis(before, ctx, host, c, links)
					require.NoError(t, err)
					got, err = native.AccumulateAnalysis(ctx, host, other, links)
					require.NoError(t, err)
					require.Equal(t, want, got)
					require.Equal(t, analysisLogicalState(t, before), analysisLogicalState(t, after))
				}
			})
		}
	}
}

func TestNativeAnalysisCommitsOutcomeAndTrapOnce(t *testing.T) {
	s := analysisFixture(t, "deprioritize")
	c, links := analysisMessage(t, s, "source.test", 1, false)
	version := s.db.MaxVersion()
	native, ok := interface{}(s).(nativeAnalysisAccumulator)
	require.True(t, ok)
	_, err := native.AccumulateAnalysis(context.Background(), "delivery", c, links)
	require.NoError(t, err)
	require.Equal(t, version+1, s.db.MaxVersion())
	counts, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 1, counts["terminal_outcomes"])
	require.Zero(t, counts["pending_and_active"])
}

func TestNativeAnalysisRetryAndLatePublicationSurviveRestart(t *testing.T) {
	ctx := context.Background()
	p := retryParams(t.TempDir())
	s, err := OpenStore(p)
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()
	activateOriginFixture(t, s)
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://retry.test/page"}))
	rows, err := s.Candidates(ctx, "breadth_first", "", 4)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	reserved, err := s.Reserve(ctx, rows[0])
	require.NoError(t, err)
	c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: reserved.Request, Retryable: true, FailureClass: "timeout"}}
	native := interface{}(s).(nativeAnalysisAccumulator)
	_, err = native.AccumulateAnalysis(ctx, "failed-attempt", c, nil)
	require.NoError(t, err)
	require.NoError(t, s.Published(reserved), "completion may precede publication acknowledgment")
	require.NoError(t, s.Close())
	s, err = OpenStore(p)
	require.NoError(t, err)
	s.clock = func() time.Time { return time.Now().Add(time.Second) }
	require.NoError(t, s.DrainRetries(ctx, 128))
	rows, err = s.Candidates(ctx, "breadth_first", "", 4)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, 1, rows[0].Request.Attempt)
	require.NotEqual(t, c.RequestID, rows[0].Request.RequestID)
	native = interface{}(s).(nativeAnalysisAccumulator)
	_, err = native.AccumulateAnalysis(ctx, "old-attempt-replay", c, nil)
	require.NoError(t, err)
	counts, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 1, counts["pending_and_active"])
	require.Zero(t, counts["terminal_outcomes"])
	c = message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: rows[0].Request, Success: true, HTTPCode: 200}}
	_, err = native.AccumulateAnalysis(ctx, "successful-retry", c, nil)
	require.NoError(t, err)
	counts, err = s.Counts()
	require.NoError(t, err)
	require.Zero(t, counts["pending_and_active"])
	require.Zero(t, counts["retry_pending"])
	require.EqualValues(t, 1, counts["terminal_outcomes"])
}

func TestNativeAnalysisFailureRollsBackOutcomeAndRecovers(t *testing.T) {
	s := analysisFixture(t, "deprioritize")
	c, links := analysisMessage(t, s, "source.test", 1, false)
	var a features.Adversarial
	require.NoError(t, c.Load(features.AdversarialField, &a))
	_, err := s.ObserveTrap(context.Background(), *a.Structure)
	require.NoError(t, err)
	var familyKey string
	var original []byte
	require.NoError(t, s.update(func(tx *badger.Txn) error {
		ids, err := structureCandidates(tx, "trap/band/", a.Structure.Signature)
		require.NoError(t, err)
		require.Len(t, ids, 1)
		for id := range ids {
			familyKey = "trap/family/" + id
		}
		item, err := tx.Get([]byte(familyKey))
		require.NoError(t, err)
		original, err = item.ValueCopy(nil)
		require.NoError(t, err)
		return tx.Set([]byte(familyKey), []byte("synthetic corrupt family"))
	}))
	version := s.db.MaxVersion()
	native, ok := interface{}(s).(nativeAnalysisAccumulator)
	require.True(t, ok)
	_, err = native.AccumulateAnalysis(context.Background(), "delivery", c, links)
	require.Error(t, err)
	require.Equal(t, version, s.db.MaxVersion())
	counts, err := s.Counts()
	require.NoError(t, err)
	require.Zero(t, counts["terminal_outcomes"])
	require.EqualValues(t, 1, counts["pending_and_active"])
	require.NoError(t, s.update(func(tx *badger.Txn) error { return tx.Set([]byte(familyKey), original) }))
	_, err = native.AccumulateAnalysis(context.Background(), "delivery", c, links)
	require.NoError(t, err)
	counts, err = s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 1, counts["terminal_outcomes"])
}
