package frontier

import (
	"context"
	"fmt"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestPreparedEvidenceBatchMatchesExistingClassifier(t *testing.T) {
	for _, mode := range []string{"off", "observe", "deprioritize"} {
		t.Run(mode, func(t *testing.T) {
			settings := repetition.Default()
			settings.Mode = mode
			s := repeatedTestStore(t, settings)
			if mode != "off" {
				confirmRepeatedFixture(t, s)
			}
			s.EnableEvidenceOwner()
			inputs := make([]EvidenceInput, 128)
			expected := make([]Candidate, len(inputs))
			for i := range inputs {
				c := Candidate{Request: message.FetcherRequest{URI: fmt.Sprintf("http://target.test/%d", i), Origin: "http://mirror-0.test/"}}
				switch i % 4 {
				case 0:
					c.NormalPinned = true
				case 1:
					c.Terminal = 123
				case 2:
					c.Origins = []int64{}
				}
				inputs[i] = EvidenceInput{Candidate: c, Incoming: "http://mirror-0.test/"}
				var err error
				expected[i], err = s.ClassifyEvidenceCandidate(context.Background(), c, inputs[i].Incoming)
				require.NoError(t, err)
			}
			prepared, err := s.PrepareEvidenceBatch(context.Background(), inputs)
			require.NoError(t, err)
			for i, p := range prepared {
				require.Equal(t, expected[i], p.Candidate)
				require.True(t, p.Revision.Current())
				if inputs[i].Candidate.Origins != nil {
					require.Empty(t, inputs[i].Candidate.Origins)
				}
			}
			require.NoError(t, s.update(func(tx *badger.Txn) error { return tx.Set([]byte("synthetic/revision"), []byte("change")) }))
			for i, p := range prepared {
				_, pure := independentEvidence(inputs[i].Candidate, inputs[i].Incoming, mode)
				require.Equal(t, pure, p.Revision.Current(), "index %d", i)
			}
		})
	}
}

func TestPreparedEvidenceEmptyStoreVersionAndClose(t *testing.T) {
	settings := repetition.Default()
	s, err := OpenStore(StoreParams{Path: t.TempDir(), RepeatedPages: &settings})
	require.NoError(t, err)
	s.EnableEvidenceOwner()
	input := EvidenceInput{Candidate: Candidate{Request: message.FetcherRequest{URI: "https://target.test/", Origin: "https://source.test/"}}, Incoming: "https://source.test/"}
	prepared, err := s.PrepareEvidenceBatch(context.Background(), []EvidenceInput{input})
	require.NoError(t, err)
	require.True(t, prepared[0].Revision.Current())
	require.NoError(t, s.Close())
	require.False(t, prepared[0].Revision.Current())
}

func TestPreparedEvidenceRequiresBoundedCommittedOwner(t *testing.T) {
	settings := repetition.Default()
	s := repeatedTestStore(t, settings)
	input := EvidenceInput{Candidate: Candidate{Request: message.FetcherRequest{URI: "https://target.test/", Origin: "https://source.test/"}}, Incoming: "https://source.test/"}
	_, err := s.PrepareEvidenceBatch(context.Background(), []EvidenceInput{input})
	require.Error(t, err)
	require.Contains(t, err.Error(), "committed evidence owner")
	s.EnableEvidenceOwner()
	_, err = s.PrepareEvidenceBatch(context.Background(), make([]EvidenceInput, 129))
	require.Error(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = s.PrepareEvidenceBatch(ctx, []EvidenceInput{input})
	require.ErrorIs(t, err, context.Canceled)
}

func TestBatchedTrapHintsMatchCanonicalSiteAndOverrides(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	s.EnableEvidenceOwner()
	require.NoError(t, s.update(func(tx *badger.Txn) error {
		for _, key := range []string{"trap/blocked/blocked.test", "trap/blocked/allowed.test", "trap/allow/allowed.test"} {
			if err := write(tx, key, TrapDecision{}); err != nil {
				return err
			}
		}
		return nil
	}))
	uris := []string{"https://blocked.test/", "https://sub.blocked.test/path", "https://allowed.test/", "https://other.test/"}
	hints, err := s.EvidenceTrapExclusions(context.Background(), uris)
	require.NoError(t, err)
	for i, uri := range uris {
		single, err := s.EvidenceTrapExcluded(context.Background(), uri)
		require.NoError(t, err)
		require.Equal(t, single, hints[i])
	}
	require.True(t, hints[0])
	require.True(t, hints[1])
	require.False(t, hints[2])
	require.False(t, hints[3])
	_, err = s.EvidenceTrapExclusions(context.Background(), make([]string, 129))
	require.Error(t, err)
}
