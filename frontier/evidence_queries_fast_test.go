package frontier

import (
	"context"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestEvidenceNormalProvenanceDoesNotJoinUnrelatedRead(t *testing.T) {
	settings := repetition.Default()
	s, err := OpenStore(StoreParams{Path: t.TempDir(), RepeatedPages: &settings})
	require.NoError(t, err)
	defer s.Close()
	s.EnableEvidenceOwner()
	s.originViews.mu.Lock()
	current := s.originViews.current
	s.originViews.mu.Unlock()
	current.mu.Lock()
	locked := true
	defer func() {
		if locked {
			current.mu.Unlock()
		}
	}()
	c := Candidate{Request: message.FetcherRequest{URI: "https://target.test/", Origin: "https://source.test/"}, NormalPinned: true, Repeated: true, Origins: []int64{7}}
	done := make(chan error, 1)
	go func() {
		got, e := s.ClassifyEvidenceCandidate(context.Background(), c, "https://new-source.test/")
		if e == nil && (got.Repeated || !got.NormalPinned || len(got.Origins) != 1) {
			e = context.Canceled
		}
		done <- e
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(100 * time.Millisecond):
		current.mu.Unlock()
		locked = false
		require.NoError(t, <-done)
		t.Fatal("normal pinned admission waited for unrelated evidence decoding")
	}
}

func TestEvidencePureProvenanceMatchesTransactionalClassification(t *testing.T) {
	for _, mode := range []string{"off", "observe", "deprioritize"} {
		settings := repetition.Default()
		settings.Mode = mode
		s, err := OpenStore(StoreParams{Path: t.TempDir(), RepeatedPages: &settings})
		require.NoError(t, err)
		for _, terminal := range []int64{0, 123} {
			for _, pinned := range []bool{false, true} {
				for _, incoming := range []string{"", "https://new-source.test/"} {
					if !pinned && incoming != "" {
						continue
					}
					c := Candidate{Request: message.FetcherRequest{URI: "https://target.test/", Origin: "https://source.test/"}, NormalPinned: pinned, Repeated: true, Origins: []int64{7}, Terminal: terminal}
					expected := c
					if mode == "off" {
						if terminal == 0 {
							expected.Repeated = false
						}
					} else {
						require.NoError(t, s.view(func(tx *badger.Txn) error {
							cache := newRepeatedClassifier(s, tx)
							if e := s.mergeRepeatedOrigins(&expected, incoming, cache); e != nil {
								return e
							}
							if terminal == 0 {
								var e error
								expected.Repeated, e = s.candidateRepeated(tx, expected, cache)
								return e
							}
							return nil
						}))
					}
					got, e := s.ClassifyEvidenceCandidate(context.Background(), c, incoming)
					require.NoError(t, e)
					require.Equal(t, expected, got)
				}
			}
		}
		require.NoError(t, s.Close())
	}
}
