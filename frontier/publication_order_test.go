package frontier

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestLatePublicationCannotDispatchAnotherGeneration(t *testing.T) {
	ctx := context.Background()
	settings := repetition.Default()
	settings.Mode = "deprioritize"
	s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "db"), OriginDelay: Lifetime(time.Nanosecond), RevisitAfter: Lifetime(time.Nanosecond), RepeatedPages: &settings})
	require.NoError(t, err)
	defer s.Close()
	uri := "https://generation.test/page"
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri, Depth: 5}))
	rows, _, err := s.Pending(ctx, "", 1)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	old, err := s.Reserve(ctx, rows[0])
	require.NoError(t, err)
	// The old delivery completes while its publication callback is delayed.
	require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: old.Request, Success: true, HTTPCode: 200}))
	require.NoError(t, s.DrainRecrawls(ctx, 128))
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri, Depth: 1}))
	rows, _, err = s.Pending(ctx, "", 1)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	next, err := s.Reserve(ctx, rows[0])
	require.NoError(t, err)
	require.NotEqual(t, old.Request.RequestID, next.Request.RequestID)
	require.NoError(t, s.Published(old))
	require.NoError(t, s.db.View(func(tx *badger.Txn) error {
		var current Candidate
		if err := read(tx, "u/"+uri, &current); err != nil {
			return err
		}
		require.Equal(t, "reserved", current.State, "the new generation has not been published")
		require.Equal(t, next.Request.RequestID, current.Request.RequestID)
		return nil
	}))
	_, dispatched, err := s.DispatchedRequest(uri)
	require.NoError(t, err)
	require.False(t, dispatched)
	counts, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 1, counts["reserved"])
	require.NoError(t, s.Published(next))
	request, dispatched, err := s.DispatchedRequest(uri)
	require.NoError(t, err)
	require.True(t, dispatched)
	require.Equal(t, next.Request.RequestID, request.RequestID)
}

func TestOutcomeBeforePublicationKeepsSchedulingTurn(t *testing.T) {
	for _, kind := range []string{"failure", "success", "excluded"} {
		t.Run(kind, func(t *testing.T) {
			success := kind == "success"
			ctx := context.Background()
			settings := repetition.Default()
			settings.Mode = "deprioritize"
			s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "db"), OriginDelay: Lifetime(time.Nanosecond), RepeatedPages: &settings})
			require.NoError(t, err)
			defer s.Close()
			require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "https://early-outcome.test/page"}))
			rows, _, err := s.Pending(ctx, "", 1)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			c, err := s.Reserve(ctx, rows[0])
			require.NoError(t, err)
			response := message.FetcherResponse{FetcherRequest: c.Request, Success: success, HTTPCode: 200}
			if !success {
				response.HTTPCode = 500
				response.Error = "synthetic failure"
			}
			if kind == "excluded" {
				response.HTTPCode = 0
				response.FailureClass = "excluded"
				response.Error = "synthetic exclusion"
			}
			// A fetcher can finish a durably queued request before the publisher resumes.
			require.NoError(t, s.Outcome(response))
			require.NoError(t, s.Published(c))
			step, err := s.RepeatedDispatchStep()
			require.NoError(t, err)
			require.EqualValues(t, 1, step)
			// Both callbacks may replay; the scheduling decision counts exactly once.
			require.NoError(t, s.Outcome(response))
			require.NoError(t, s.Published(c))
			step, err = s.RepeatedDispatchStep()
			require.NoError(t, err)
			require.EqualValues(t, 1, step)
		})
	}
}

func TestEarlyRetryOutcomeAndLatePublicationKeepGeneration(t *testing.T) {
	ctx := context.Background()
	settings := repetition.Default()
	settings.Mode = "deprioritize"
	params := retryParams(filepath.Join(t.TempDir(), "db"))
	params.RepeatedPages = &settings
	s, err := OpenStore(params)
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "https://retry-order.test/page"}))
	rows, _, err := s.Pending(ctx, "", 1)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	old, err := s.Reserve(ctx, rows[0])
	require.NoError(t, err)
	response := message.FetcherResponse{FetcherRequest: old.Request, Retryable: true, FailureClass: "timeout", Error: "synthetic timeout"}
	require.NoError(t, s.Outcome(response))
	require.NoError(t, s.Published(old))
	step, err := s.RepeatedDispatchStep()
	require.NoError(t, err)
	require.EqualValues(t, 1, step)
	time.Sleep(60 * time.Millisecond)
	require.NoError(t, s.DrainRetries(ctx, 128))
	rows, _, err = s.Pending(ctx, "", 1)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	next, err := s.Reserve(ctx, rows[0])
	require.NoError(t, err)
	require.Equal(t, 1, next.Request.Attempt)
	require.NoError(t, s.Published(old))
	counts, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 1, counts["reserved"])
	require.NoError(t, s.Published(next))
	require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: next.Request, Success: true, HTTPCode: 200}))
	require.NoError(t, s.Outcome(response))
	step, err = s.RepeatedDispatchStep()
	require.NoError(t, err)
	require.EqualValues(t, 1, step, "retry does not consume another fresh turn")
	counts, err = s.Counts()
	require.NoError(t, err)
	require.Zero(t, counts["reserved"])
	require.Zero(t, counts["pending_and_active"])
}

func TestEarlyOutcomeTurnRollsBackWithTransaction(t *testing.T) {
	ctx := context.Background()
	settings := repetition.Default()
	settings.Mode = "deprioritize"
	params := StoreParams{Path: filepath.Join(t.TempDir(), "db"), RepeatedPages: &settings}
	s, err := OpenStore(params)
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "https://rollback-order.test/page"}))
	rows, _, err := s.Pending(ctx, "", 1)
	require.NoError(t, err)
	c, err := s.Reserve(ctx, rows[0])
	require.NoError(t, err)
	response := message.FetcherResponse{FetcherRequest: c.Request, Success: true, HTTPCode: 200}
	aborted := errors.New("synthetic transaction abort")
	require.ErrorIs(t, s.outcome(response, func(*badger.Txn) error { return aborted }), aborted)
	step, err := s.RepeatedDispatchStep()
	require.NoError(t, err)
	require.Zero(t, step)
	counts, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 1, counts["reserved"])
	require.NoError(t, s.Outcome(response))
	require.NoError(t, s.Published(c))
	require.NoError(t, s.Close())
	s, err = OpenStore(params)
	require.NoError(t, err)
	step, err = s.RepeatedDispatchStep()
	require.NoError(t, err)
	require.EqualValues(t, 1, step)
	require.NoError(t, s.Outcome(response))
	require.NoError(t, s.Published(c))
	step, err = s.RepeatedDispatchStep()
	require.NoError(t, err)
	require.EqualValues(t, 1, step)
}

func TestPublicationBeforeOutcomeCountsTurnOnce(t *testing.T) {
	ctx := context.Background()
	settings := repetition.Default()
	settings.Mode = "deprioritize"
	s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "db"), RepeatedPages: &settings})
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "https://published-first.test/page"}))
	rows, _, err := s.Pending(ctx, "", 1)
	require.NoError(t, err)
	c, err := s.Reserve(ctx, rows[0])
	require.NoError(t, err)
	require.NoError(t, s.Published(c))
	require.NoError(t, s.Published(c))
	require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: c.Request, Success: true, HTTPCode: 200}))
	step, err := s.RepeatedDispatchStep()
	require.NoError(t, err)
	require.EqualValues(t, 1, step)
}

func TestLatePublicationCannotConsumeBetterPath(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "db"), OriginDelay: Lifetime(time.Nanosecond)})
	require.NoError(t, err)
	defer s.Close()
	uri := "https://better-path-order.test/page"
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri, Depth: 5}))
	rows, _, err := s.Pending(ctx, "", 1)
	require.NoError(t, err)
	old, err := s.Reserve(ctx, rows[0])
	require.NoError(t, err)
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri, Depth: 1}))
	rows, _, err = s.Pending(ctx, "", 1)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	next, err := s.Reserve(ctx, rows[0])
	require.NoError(t, err)
	require.Equal(t, old.Request.RequestID, next.Request.RequestID, "better paths reuse the delivery identity")
	require.NoError(t, s.Published(old))
	require.NoError(t, s.db.View(func(tx *badger.Txn) error {
		var current Candidate
		if err := read(tx, "u/"+uri, &current); err != nil {
			return err
		}
		require.Equal(t, "reserved", current.State, "the better path has not been queued yet")
		require.Equal(t, 1, current.Request.Depth)
		return nil
	}))
	require.NoError(t, s.Published(next))
	request, dispatched, err := s.DispatchedRequest(uri)
	require.NoError(t, err)
	require.True(t, dispatched)
	require.Equal(t, 1, request.Depth)
}

func TestExcludedPendingWorkDoesNotConsumeSchedulingTurn(t *testing.T) {
	ctx := context.Background()
	settings := repetition.Default()
	settings.Mode = "deprioritize"
	s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "db"), RepeatedPages: &settings})
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "https://pending-exclusion.test/file"}))
	rows, _, err := s.Pending(ctx, "", 1)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: rows[0].Request, FailureClass: "excluded"}))
	step, err := s.RepeatedDispatchStep()
	require.NoError(t, err)
	require.Zero(t, step)
}
