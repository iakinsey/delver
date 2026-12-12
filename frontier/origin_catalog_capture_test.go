package frontier

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

// A capture is useful only when the frontier and durable deliveries describe
// the same settled checkpoint. This gate opens isolated copies exclusively;
// it never starts a worker or contacts a captured destination.
func TestOriginCatalogCaptureOwnership(t *testing.T) {
	if os.Getenv("DELVER_ORIGIN_CAPTURE_OWNERSHIP") != "1" {
		t.Skip("explicit isolated capture ownership gate")
	}
	root := os.Getenv("DELVER_ORIGIN_REPLAY_ROOT")
	require.NotEmpty(t, root)
	params := realCatalogParameters(t, root)
	params.Path = filepath.Join(root, "replay-input/frontier")
	s, err := OpenStore(params)
	require.NoError(t, err)
	defer s.Close()
	type identity struct{ Request, Generation, State string }
	hash := func(uri string) string { sum := sha256.Sum256([]byte(uri)); return hex.EncodeToString(sum[:]) }
	current := map[string]identity{}
	dispatched := map[string]identity{}
	sequences := map[int64]bool{}
	var maximum, active int64
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		prefix, e := primaryPrefix(tx)
		if e != nil {
			return e
		}
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		for it.Seek([]byte(prefix)); it.ValidForPrefix([]byte(prefix)); it.Next() {
			var c Candidate
			if e := readStored(tx, string(it.Item().Key()), &c); e != nil {
				return e
			}
			if c.Sequence <= 0 || sequences[c.Sequence] {
				return fmt.Errorf("invalid or duplicate sequence")
			}
			sequences[c.Sequence] = true
			if c.Sequence > maximum {
				maximum = c.Sequence
			}
			key := hash(c.Request.URI)
			id := identity{string(c.Request.RequestID), string(c.Request.FrontierGeneration), c.State}
			if _, exists := current[key]; exists {
				return fmt.Errorf("duplicate canonical URL")
			}
			current[key] = id
			if c.Terminal == 0 && c.State != "trap_parked" {
				active++
			}
			if c.State == "dispatched" || c.State == "reserved" {
				dispatched[key] = id
			}
		}
		var ceiling int64
		if e := read(tx, "meta/sequence", &ceiling); e != nil {
			return e
		}
		if ceiling < maximum {
			return fmt.Errorf("sequence ceiling below allocated IDs")
		}
		return nil
	}))
	counts, err := s.Counts()
	require.NoError(t, err)
	require.Equal(t, active, counts["pending_and_active"], "active primary records must agree with the saved counter")
	reserved := 0
	for _, id := range dispatched {
		if id.State == "reserved" {
			reserved++
		}
	}
	require.EqualValues(t, reserved, counts["reserved"])
	var queueParams struct {
		CrawlID string `json:"crawl_id"`
	}
	queueRaw, err := os.ReadFile(filepath.Join(root, "requests-parameters.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(queueRaw, &queueParams))
	require.NotEmpty(t, queueParams.CrawlID)
	db, err := badger.Open(badger.DefaultOptions(filepath.Join(root, "replay-input/requests")).WithLogger(nil).WithReadOnly(true))
	require.NoError(t, err)
	defer db.Close()
	owned := map[string]identity{}
	queueStates := map[string]int{}
	queueMatches := map[string]string{}
	require.NoError(t, db.View(func(tx *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			key := string(it.Item().Key())
			if !strings.HasPrefix(key, queueParams.CrawlID+"\x00http") {
				continue
			}
			var record struct {
				Message types.Message
				State   string
			}
			if err := it.Item().Value(func(raw []byte) error { return json.Unmarshal(raw, &record) }); err != nil {
				return err
			}
			var req message.FetcherRequest
			if err := json.Unmarshal(record.Message.Message, &req); err != nil {
				return err
			}
			k := hash(req.URI)
			id := identity{string(req.RequestID), string(req.FrontierGeneration), record.State}
			queueStates[record.State]++
			if record.State == "pending" || record.State == "leased" {
				want, exists := current[k]
				if !exists {
					return fmt.Errorf("outstanding queue delivery missing canonical record")
				}
				if id.Request != want.Request || id.Generation != want.Generation {
					return fmt.Errorf("outstanding delivery identity mismatch")
				}
				if want.State != "reserved" && want.State != "dispatched" {
					return fmt.Errorf("outstanding delivery has incompatible frontier state %s", want.State)
				}
				owned[k] = id
			}
			if want, exists := dispatched[k]; exists && id.Request == want.Request && id.Generation == want.Generation {
				queueMatches[k] = record.State
			}
		}
		return nil
	})) // Metadata uses snake_case and contains no page bodies or credentials.
	var rawFiles struct {
		Rows []struct {
			State      string `json:"state"`
			Request    string `json:"request_id"`
			Generation string `json:"frontier_generation"`
			URI        string `json:"uri_sha256"`
		}
	}
	raw, err := os.ReadFile(filepath.Join(root, "file-queue-metadata.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &rawFiles))
	downstream := map[string]identity{}
	for _, row := range rawFiles.Rows {
		if row.State == "writing" || row.State == "abandoned_writing" || row.State == "uncommitted_enqueue" {
			continue
		}
		downstream[row.URI] = identity{row.Request, row.Generation, row.State}
	}
	completedWithoutDelivery := 0
	for key, want := range dispatched {
		state, ok := queueMatches[key]
		require.True(t, ok, "frontier reservation missing durable queue identity")
		if state == "completed" {
			got, exists := downstream[key]
			if !exists || got.Request != want.Request || got.Generation != want.Generation {
				completedWithoutDelivery++
			}
		}
	}
	require.Zero(t, completedWithoutDelivery, "completed deliveries still owned by frontier require durable downstream ownership")
	proof := map[string]interface{}{"complete": true, "primary_records": len(current), "active_records": active, "active_counter": counts["pending_and_active"], "unique_sequences": len(sequences), "maximum_sequence": maximum, "frontier_owned": len(dispatched), "queue_outstanding": len(owned), "queue_states": queueStates, "downstream_records": len(downstream), "completed_without_delivery": completedWithoutDelivery}
	raw, err = json.MarshalIndent(proof, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, "ownership-proof.json"), raw, 0600))
}
