package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"time"

	"github.com/iakinsey/delver/application"
	"github.com/iakinsey/delver/frontier"
	lab "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
)

type residentBaseline struct {
	CompleteActiveSet  bool   `json:"complete_active_set"`
	EmptyRequestQueues bool   `json:"empty_request_queues"`
	Version            int    `json:"version"`
	SourceSHA          string `json:"source_sha256"`
	RowsSHA            string `json:"rows_sha256"`
	Policy             string `json:"policy_digest"`
	RowsFile           string `json:"rows_file"`
	Records            int    `json:"records"`
	MaxSequence        uint64 `json:"max_sequence"`
}

func loadResidentBaseline(ctx context.Context, root, path string, database *lab.Lab, manifest lab.Manifest, policy *protection.Policy) ([]lab.ResidentChange, uint64, error) {
	if !beneath(root, path) {
		return nil, 0, errors.New("resident baseline must be inside isolated root")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, err
	}
	var proof residentBaseline
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&proof); err != nil {
		return nil, 0, err
	}
	if err = decoder.Decode(new(interface{})); err != io.EOF {
		return nil, 0, errors.New("trailing baseline manifest")
	}
	if !proof.CompleteActiveSet || !proof.EmptyRequestQueues || proof.Version != 1 || proof.SourceSHA != manifest.SourceSHA256 || proof.Policy != policy.RecoveryPolicy().Digest || proof.Records < 1 || proof.MaxSequence < 1 || proof.MaxSequence > math.MaxInt64 || len(proof.RowsSHA) != 64 {
		return nil, 0, errors.New("unsupported or mismatched resident baseline proof")
	}
	rowsPath := filepath.Join(filepath.Dir(path), proof.RowsFile)
	if filepath.IsAbs(proof.RowsFile) || !beneath(root, rowsPath) {
		return nil, 0, errors.New("resident rows must remain inside isolated root")
	}
	file, err := os.Open(rowsPath)
	if err != nil {
		return nil, 0, err
	}
	defer file.Close()
	hash := sha256.New()
	scan := bufio.NewScanner(io.TeeReader(file, hash))
	scan.Buffer(make([]byte, 64<<10), 2<<20)
	views := map[int]lab.ReadView{}
	defer func() {
		for _, view := range views {
			view.Close()
		}
	}()
	var initial []lab.ResidentChange
	for scan.Scan() {
		if err = ctx.Err(); err != nil {
			return nil, 0, err
		}
		if len(initial) >= proof.Records {
			return nil, 0, errors.New("baseline exceeds captured record count")
		}
		var change lab.ResidentChange
		decoder := json.NewDecoder(bytes.NewReader(scan.Bytes()))
		decoder.DisallowUnknownFields()
		if err = decoder.Decode(&change); err != nil {
			return nil, 0, err
		}
		if err = decoder.Decode(new(interface{})); err != io.EOF {
			return nil, 0, errors.New("trailing baseline row data")
		}
		if change.Candidate != nil || (len(change.Row.Payload) != 0 && !bytes.Equal(bytes.TrimSpace(change.Row.Payload), []byte("null"))) || change.Outcome != nil || change.Origin != nil || change.SiteReward != nil || change.ExpectedRevision != nil {
			return nil, 0, errors.New("baseline must contain scheduling metadata only")
		}
		change.Row.Payload = nil
		initial = append(initial, change)
	}
	if err = scan.Err(); err != nil {
		return nil, 0, err
	}
	if len(initial) != proof.Records || hex.EncodeToString(hash.Sum(nil)) != proof.RowsSHA {
		return nil, 0, errors.New("resident baseline count/checksum mismatch")
	}
	// The capture determines membership and traversal order. Sort only the
	// bootstrap payload reads by stable ID for locality; do not reconstruct
	// runnable ordering from the cold database or change durable sequence keys.
	sort.Slice(initial, func(i, j int) bool { return initial[i].Row.ID < initial[j].Row.ID })
	for i, change := range initial {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		if i > 0 && initial[i-1].Row.ID == change.Row.ID {
			return nil, 0, errors.New("duplicate resident baseline identity")
		}
		owner, err := manifest.RouteCanonicalSite(change.Row.Site)
		if err != nil {
			return nil, 0, err
		}
		view := views[owner.Shard]
		if view == nil {
			engine, err := database.ResidentOwner(owner)
			if err != nil {
				return nil, 0, err
			}
			view, err = engine.(lab.Snapshotter).ReadView(ctx)
			if err != nil {
				return nil, 0, err
			}
			views[owner.Shard] = view
		}
		record, err := lab.LoadResidentRecord(ctx, view, change.Row.ID, policy)
		if err != nil {
			return nil, 0, err
		}
		row, err := lab.CandidatePending(record)
		if err != nil {
			return nil, 0, err
		}
		expected := row
		expected.Payload = nil
		if !reflect.DeepEqual(change.Row, expected) || change.State != record.Candidate.State || uint64(record.Candidate.Sequence) > proof.MaxSequence {
			return nil, 0, errors.New("baseline differs from captured cold identity/state/order")
		}
		change.Row = row
		initial[i] = change
	}
	return initial, proof.MaxSequence, nil
}

// No live external mode exists until complete native cleanup/checkpoints pass.
// These explicit errors prevent the application claiming an unsupported cleanup
// succeeded. The private synthetic fixture aborts on any protection incident.
type residentExperimentResource struct {
	*lab.ResidentFrontier
	policy *protection.Policy
}

func (s *residentExperimentResource) SetProtection(p *protection.Policy) {
	if p != s.policy {
		panic("resident policy ownership changed")
	}
}
func (s *residentExperimentResource) PurgeMatching(context.Context, func(string) bool) error {
	return errors.New("resident experiment cleanup is not integrated; external operation is prohibited")
}
func (s *residentExperimentResource) VerifyNoMatches(context.Context, func(string) bool) error {
	return errors.New("resident experiment cleanup cannot yet be verified")
}

func registerResident(root, baseline string) {
	application.RegisterResourceWithRuntime("frontier_store", func(ctx context.Context, raw json.RawMessage, deps application.RuntimeDependencies) (interface{}, error) {
		p := frontier.StoreParams{Retention: frontier.DefaultRetention()}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&p); err != nil {
			return nil, err
		}
		client := deps.Configuration.HTTPClient
		if deps.Configuration.RetainTextContent || client.Protection == nil || !client.RequireProxy || client.Socks5Url == "" || len(client.AllowedHostSuffixes) != 1 || client.AllowedHostSuffixes[0] != "onion" {
			return nil, errors.New("captured required proxy, onion restriction, protection and disabled text retention required")
		}
		if !beneath(root, p.Path+".shards") {
			return nil, errors.New("resident shards must remain inside isolated root")
		}
		if deps.Configuration.Traps != nil {
			p.Traps = deps.Configuration.Traps
		}
		p.ExcludedExtensions = append(p.ExcludedExtensions, client.ExcludedExtensions...)
		rawManifest, err := os.ReadFile(filepath.Join(p.Path+".shards", "manifest.json"))
		if err != nil {
			return nil, err
		}
		var manifest lab.Manifest
		if err = json.Unmarshal(rawManifest, &manifest); err != nil {
			return nil, err
		}
		if err = manifest.Validate(); err != nil {
			return nil, err
		}
		total := p.CacheBudgetMB
		if total == 0 {
			total = 64
		}
		residentBudget := int64(total)<<20 - manifest.BudgetBytes
		if residentBudget < 1<<20 {
			return nil, errors.New("configured frontier allocation leaves no resident working budget")
		}
		database, err := lab.Open(p.Path + ".shards")
		if err != nil {
			return nil, err
		}
		successful := false
		defer func() {
			if !successful {
				database.Close()
			}
		}()
		bootstrapStart := time.Now()
		fmt.Fprintln(os.Stderr, "resident baseline verification started")
		initial, seed, err := loadResidentBaseline(ctx, root, baseline, database, manifest, client.Protection)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(os.Stderr, "resident baseline verification complete: records=%d elapsed_ms=%d\n", len(initial), time.Since(bootstrapStart).Milliseconds())
		analyzer, err := frontier.NewEvidenceAnalyzer(p)
		if err != nil {
			return nil, err
		}
		detector, err := lab.NewResidentDetector(database, analyzer, client.Protection)
		if err != nil {
			return nil, err
		}
		ownerStart := time.Now()
		fmt.Fprintf(os.Stderr, "resident owner bootstrap started: records=%d working_budget_bytes=%d\n", len(initial), residentBudget)
		store, err := lab.NewResidentFrontier(ctx, database, p, client.Protection, detector, initial, seed, residentBudget)
		if err != nil {
			fmt.Fprintf(os.Stderr, "resident owner bootstrap failed: %v\n", err)
			return nil, fmt.Errorf("resident application startup (%d active records, %d working bytes): %w", len(initial), residentBudget, err)
		}
		fmt.Fprintf(os.Stderr, "resident owner bootstrap complete: elapsed_ms=%d\n", time.Since(ownerStart).Milliseconds())
		ownerEngine, e := database.ResidentOwner(manifest.Owners[0])
		if e != nil {
			store.Close()
			return nil, e
		}
		marker := []byte("resident/isolated-recovery-complete")
		expected := []byte("1/" + manifest.SourceSHA256)
		previous, e := ownerEngine.Get(ctx, marker)
		if e == nil && !bytes.Equal(previous, expected) {
			store.Close()
			return nil, errors.New("isolated recovery source changed")
		}
		if e != nil && !errors.Is(e, lab.ErrNotFound) {
			store.Close()
			return nil, e
		}
		if errors.Is(e, lab.ErrNotFound) {
			var recovery []string
			for _, c := range initial {
				if c.State == "reserved" || c.State == "dispatched" {
					recovery = append(recovery, c.Row.URI)
				}
			}
			recovered := 0
			for len(recovery) > 0 {
				n := min(128, len(recovery))
				count, e := store.RecoverIsolatedDeliveries(ctx, recovery[:n])
				if e != nil {
					store.Close()
					return nil, e
				}
				recovered += count
				recovery = recovery[n:]
			}
			if e = ownerEngine.Commit(ctx, []lab.Mutation{{Record: lab.Record{Key: marker, Value: expected}}}); e != nil {
				store.Close()
				return nil, e
			}
			fmt.Fprintf(os.Stderr, "resident isolated recovery: %d uncopied deliveries returned to pending\n", recovered)
		}
		successful = true
		return &residentExperimentResource{store, client.Protection}, nil
	}, application.ContentMetadataOnly, application.ProtectionSupport{ConcurrentCleanup: true, Configuration: func(raw json.RawMessage, _ func(string) bool) (json.RawMessage, error) { return raw, nil }})
}
