package application

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/history"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
	"io"
	"syscall"
	"time"
)

type RepeatedAnalysisProgress struct {
	Detector         string `json:"detector,omitempty"`
	SettingsHash     string `json:"settings_hash,omitempty"`
	ProfileVersion   int    `json:"profile_version"`
	ReadComplete     bool   `json:"read_complete"`
	RoutingTarget    int64  `json:"routing_target"`
	ProjectionTarget int64  `json:"projection_target"`
	RunID            string `json:"run_id"`
	Epoch            int64  `json:"epoch"`
	Offset           int64  `json:"offset"`
	Limit            int64  `json:"limit"`
	File             string `json:"file"`
	Records          int64  `json:"records"`
	Oversized        int64  `json:"oversized"`
	Unavailable      int64  `json:"unavailable"`
	Protected        int64  `json:"protected"`
	Complete         bool   `json:"complete"`
}

func resultPaths(run CrawlRun, root string) ([]string, error) {
	paths := []string{}
	a, err := prepareRunPipeline(root, run)
	if err != nil {
		return nil, err
	}
	for _, worker := range historyOutputWorkers(a) {
		var p struct {
			Path string `json:"path"`
		}
		if err = json.Unmarshal(worker.Parameters, &p); err != nil {
			return nil, err
		}
		paths = append(paths, p.Path)
	}
	return paths, nil
}
func resultPath(run CrawlRun, root string) (string, error) {
	paths, e := resultPaths(run, root)
	if e != nil {
		return "", e
	}
	if len(paths) == 0 {
		return "", fmt.Errorf("stored successful analyses unavailable: no supported result sink")
	}
	return paths[0], nil
}

func boundedAnalysisLine(ctx context.Context, r *bufio.Reader) ([]byte, int64, error) {
	const maximum = 8 << 20
	var line []byte
	var n int64
	oversized := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, n, err
		}
		part, err := r.ReadSlice('\n')
		n += int64(len(part))
		if !oversized {
			if len(line)+len(part) > maximum {
				line = nil
				oversized = true
			} else {
				line = append(line, part...)
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if oversized {
			return nil, n, err
		}
		return line, n, err
	}
}

type nativeStoredRepeatedAnalyzer interface {
	AnalyzeStoredRepeated(context.Context, string, message.CompositeAnalysis, []string) error
	MaintainStoredRepeated(context.Context) (bool, error)
}

func (w *Workspace) executeRepeatedAnalysis(parent context.Context, r *CrawlRecord, slot *crawlSlot, op *Operation) error {
	var req repeatedRequest
	if err := json.Unmarshal(op.Input, &req); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	w.mu.Lock()
	if w.repeatedJobs == nil {
		w.repeatedJobs = map[string]context.CancelFunc{}
	}
	progress := RepeatedAnalysisProgress{ProfileVersion: repetition.ProfileVersion, Epoch: time.Now().UnixNano(), RunID: req.RunID}
	if req.Resume != "" {
		previous := r.Operations[req.Resume]
		if previous == nil {
			for _, candidate := range r.Operations {
				if candidate.ID == req.Resume {
					previous = candidate
					break
				}
			}
		}
		if previous == nil || previous.Analysis == nil || previous.Action != op.Action {
			w.mu.Unlock()
			return fmt.Errorf("analysis checkpoint unavailable")
		}
		if previous.Analysis.ProfileVersion != repetition.ProfileVersion {
			w.mu.Unlock()
			return fmt.Errorf("analysis checkpoint uses a previous profile version; start a new stored analysis")
		}
		progress = *previous.Analysis
	}
	if progress.RunID == "" && len(r.Runs) > 0 {
		progress.RunID = r.Runs[len(r.Runs)-1].ID
	}
	if op.Action == "trap_analyze" {
		if progress.Detector != "" && progress.Detector != "traps-v1" {
			w.mu.Unlock()
			return fmt.Errorf("incompatible trap analysis checkpoint")
		}
		progress.Detector = "traps-v1"
	}
	initial := progress
	op.Analysis = &initial
	if err := w.saveLocked(); err != nil {
		w.mu.Unlock()
		return err
	}
	w.repeatedJobs[r.ID] = cancel
	if op.CancelRequested {
		cancel()
	}
	w.mu.Unlock()
	defer func() { w.mu.Lock(); delete(w.repeatedJobs, r.ID); w.mu.Unlock() }()
	// A run's sink path is immutable during its serialized analysis operation.
	var sourcePath string
	for !progress.Complete {
		if err := ctx.Err(); err != nil {
			return err
		}
		slot.mu.Lock()
		process := func(store *frontier.Store, ledger *report.Store, run CrawlRun, native nativeStoredRepeatedAnalyzer) error {
			progress.RunID = run.ID
			if op.Action == "trap_analyze" {
				raw, _ := json.Marshal(run.Definition.Traps)
				digest := fmt.Sprintf("%x", sha256.Sum256(raw))
				if progress.SettingsHash != "" && progress.SettingsHash != digest {
					return fmt.Errorf("trap analysis settings changed; start a new analysis")
				}
				progress.SettingsHash = digest
			}
			if w.protection.HasUnfinished() {
				return fmt.Errorf("analysis interrupted by protection cleanup; resume after cleanup")
			}
			var err error
			if !progress.ReadComplete {
				if sourcePath == "" {
					sourcePath, err = resultPath(run, w.runRoot(r.ID, run.ID))
					if err != nil {
						return err
					}
				}
				file, err := history.Open(sourcePath)
				if err != nil {
					return fmt.Errorf("stored analyses unavailable: %w", err)
				}
				defer file.Close()
				stat, err := file.Stat()
				if err != nil {
					return err
				}
				if !stat.Mode().IsRegular() {
					return fmt.Errorf("results are not a regular file")
				}
				identity := fmt.Sprintf("%d", stat.ModTime().UnixNano())
				if st, ok := stat.Sys().(*syscall.Stat_t); ok {
					identity = fmt.Sprintf("%d:%d", st.Dev, st.Ino)
				}
				if progress.File != identity || stat.Size() < progress.Offset {
					progress.File = identity
					progress.Offset = 0
					progress.Limit = stat.Size()
				}
				if _, err = file.Seek(progress.Offset, io.SeekStart); err != nil {
					return err
				}
				reader := bufio.NewReaderSize(io.LimitReader(file, progress.Limit-progress.Offset), 64<<10)
				batch := make([]frontier.RepeatedAnalysis, 0, 64)
				for n := 0; n < 64; n++ {
					if err := ctx.Err(); err != nil {
						return err
					}
					if w.protection.HasUnfinished() {
						return fmt.Errorf("analysis interrupted by protection cleanup; resume after cleanup")
					}
					line, size, readErr := boundedAnalysisLine(ctx, reader)
					if size == 0 && readErr == io.EOF {
						progress.ReadComplete = true
						break
					}
					// A live writer may have an incomplete last record. Leave its offset for
					// a later explicit pass rather than treating partial JSON as an analysis.
					if readErr == io.EOF && size > 0 && len(line) > 0 && line[len(line)-1] != '\n' {
						progress.Unavailable++
						progress.ReadComplete = true
						break
					}
					if readErr != nil && readErr != io.EOF {
						return readErr
					}
					if line == nil {
						progress.Oversized++
						progress.Offset += size
						continue
					}
					var envelope types.Message
					var c message.CompositeAnalysis
					if json.Unmarshal(bytes.TrimSpace(line), &envelope) != nil || envelope.MessageType != types.CompositeAnalysisType || json.Unmarshal(envelope.Message, &c) != nil {
						progress.Unavailable++
						progress.Offset += size
						continue
					}
					if _, err := frontier.Normalize(c.URI, ""); err != nil {
						progress.Unavailable++
						progress.Offset += size
						continue
					}
					if !c.Success {
						progress.Offset += size
						continue
					}
					if op.Action == "trap_analyze" && c.Timestamp <= 0 {
						progress.Unavailable++
						progress.Offset += size
						continue
					}
					// Old saved records without a final location cannot establish
					// which host supplied the content. Do not guess ownership.
					if _, normalizeErr := frontier.Normalize(c.EffectiveURI, ""); c.EffectiveURI == "" || normalizeErr != nil {
						progress.Unavailable++
						progress.Offset += size
						continue
					}
					if err = w.protection.CheckPayload(envelope.Message); errors.Is(err, protection.ErrBlocked) {
						progress.Protected++
						progress.Offset += size
						continue
					} else if err != nil {
						return err
					}
					var links features.URIs
					c.LoadPermissive(features.UrlField, &links)
					id := envelope.ID
					if c.AnalysisEvidence != nil && c.AnalysisEvidence.DeliveryID != "" {
						id = c.AnalysisEvidence.DeliveryID
					}
					if id == "" {
						id = fmt.Sprintf("%x", sha256.Sum256(line))
					}
					if native != nil {
						if err := native.AnalyzeStoredRepeated(ctx, id, c, links); errors.Is(err, protection.ErrBlocked) {
							progress.Protected++
						} else if err != nil {
							return err
						} else {
							progress.Records++
						}
						progress.Offset += size
						if readErr == io.EOF {
							progress.ReadComplete = true
							break
						}
						continue
					}
					prepared, prepareErr := store.PrepareRepeatedAnalysis(ctx, id, c, links)
					if prepareErr != nil {
						return prepareErr
					}
					batch = append(batch, prepared)
					progress.Offset += size
					if readErr == io.EOF {
						progress.ReadComplete = true
						break
					}
				}
				if native != nil {
					// Each native owner has synchronously committed its replayable observation.
				} else if err = store.AnalyzeRepeatedBatch(ctx, batch, progress.Epoch); errors.Is(err, protection.ErrBlocked) {
					// A policy change between preparation and commit must not drop
					// unrelated records. Recheck each item behind the same fence.
					for _, item := range batch {
						if err = store.AnalyzeRepeatedBatch(ctx, []frontier.RepeatedAnalysis{item}, progress.Epoch); errors.Is(err, protection.ErrBlocked) {
							progress.Protected++
						} else if err != nil {
							return err
						} else {
							progress.Records++
						}
					}
				} else if err != nil {
					return err
				} else {
					progress.Records += int64(len(batch))
				}
			}

			if native != nil {
				done, err := native.MaintainStoredRepeated(ctx)
				if err != nil {
					return err
				}
				progress.Complete = progress.ReadComplete && done
				return nil
			}
			if err = store.MaintainRepeatedRouting(ctx, 128); err != nil {
				return err
			}
			state, err := store.RepeatedPages(ctx, "", "", 1)
			if err != nil {
				return err
			}
			if progress.ReadComplete && progress.RoutingTarget == 0 {
				progress.RoutingTarget = state.Routing.Target
				progress.ProjectionTarget = state.Revision
			}
			if err = store.FlushRepeated(ctx, ledger); err != nil {
				return err
			}
			projected, err := ledger.RepeatedRevision(ctx)
			if err != nil {
				return err
			}
			progress.Complete = progress.ReadComplete && state.Routing.Completed >= progress.RoutingTarget && projected >= progress.ProjectionTarget
			return nil
		}
		handled, err := w.withOriginFrontier(ctx, r, slot, progress.RunID, func(resource interface{}, run CrawlRun) error {
			var native nativeStoredRepeatedAnalyzer
			if op.Action == "trap_analyze" {
				owner, ok := resource.(nativeStoredTrapAnalyzer)
				if !ok {
					return fmt.Errorf("frontier does not declare stored trap analysis support")
				}
				native = storedTrapAdapter{owner}
			} else {
				native, _ = resource.(nativeStoredRepeatedAnalyzer)
			}
			if native == nil {
				return fmt.Errorf("native frontier does not declare stored-analysis support")
			}
			return process(nil, nil, run, native)
		})
		if !handled && op.Action == "trap_analyze" {
			err = fmt.Errorf("frontier does not declare stored trap analysis support")
		} else if !handled {
			err = w.withRepeatedStore(ctx, r, slot, progress.RunID, func(store *frontier.Store, ledger *report.Store, run CrawlRun) error {
				return process(store, ledger, run, nil)
			})
		}
		slot.mu.Unlock()
		if err != nil {
			return err
		}
		w.mu.Lock()
		copy := progress
		op.Analysis = &copy
		op.Updated = time.Now().Unix()
		err = w.saveLocked()
		w.mu.Unlock()
		if err != nil {
			return err
		}
		if handled && progress.ReadComplete && !progress.Complete {
			// Limited lookup or a not-yet-committed live source can leave
			// reconciliation pending. Yield outside both workspace locks rather
			// than spinning and repeatedly reopening a stopped run's owners.
			timer := time.NewTimer(25 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	return nil
}

// The reader, operation checkpoints and cancellation path are shared. A stored
// trap pass cannot publish discoveries or initiate fetches.
type nativeStoredTrapAnalyzer interface {
	AnalyzeStoredTraps(context.Context, string, message.CompositeAnalysis, []string) error
	MaintainStoredTraps(context.Context) (bool, error)
}
type storedTrapAdapter struct{ nativeStoredTrapAnalyzer }

func (a storedTrapAdapter) AnalyzeStoredRepeated(ctx context.Context, id string, c message.CompositeAnalysis, links []string) error {
	return a.AnalyzeStoredTraps(ctx, id, c, links)
}
func (a storedTrapAdapter) MaintainStoredRepeated(ctx context.Context) (bool, error) {
	return a.MaintainStoredTraps(ctx)
}
