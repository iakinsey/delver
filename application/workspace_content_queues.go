package application

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/report"
)

func ownedContentPath(root, path string) error {
	relative, e := filepath.Rel(root, path)
	if e != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
		return fmt.Errorf("text cleanup requires unambiguous run-owned storage")
	}
	return nil
}
func readContentFile(path string) ([]byte, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	info, e := f.Stat()
	if e != nil {
		return nil, e
	}
	if !info.Mode().IsRegular() || info.Size() > 128<<20 {
		return nil, fmt.Errorf("unsupported or oversized stored record")
	}
	return io.ReadAll(io.LimitReader(f, 128<<20+1))
}
func (w *Workspace) prepareContentDocument(ctx context.Context, ledger *report.Store, p *textPreparation, app config.Application, source, kind string, raw []byte) error {
	identity := fmt.Sprintf("%x", sha256.Sum256(raw))
	previous, e := ledger.ContentSource(ctx, p.JobID, source)
	if e == nil {
		if previous.Identity != identity || previous.Kind != kind {
			return fmt.Errorf("stored queue source changed; prepare again")
		}
		return nil
	}
	if !errors.Is(e, sql.ErrNoRows) {
		return e
	}
	_, proofs, e := content.Document(raw, contentSettings(app), w.protection, app.Config.ContentBodyFields...)
	if e != nil {
		return e
	}
	next := *p
	receipts := []report.ContentReceipt{}
	for i, proof := range proofs {
		if e = w.enforcePreparedAssessment(proof, p.CrawlID, p.RunID, app.Config.HTTPClient.RestrictedPurgeDepth); e != nil {
			return e
		}
		next.Records++
		next.TextOutputs += int64(proof.TextOutputs)
		next.NgramOutputs += int64(proof.NgramOutputs)
		if proof.BodyAvailable {
			next.Evaluable++
		} else {
			next.Unavailable++
		}
		receipts = append(receipts, report.ContentReceipt{Source: source, Position: int64(i), Proof: proof})
	}
	// Even large output arrays commit comparison receipts in bounded transactions.
	for len(receipts) > 128 {
		if e = ledger.CommitContentRetention(ctx, p.JobID, p, receipts[:128]); e != nil {
			return e
		}
		receipts = receipts[128:]
	}
	if e = ledger.CommitContentRetention(ctx, p.JobID, next, receipts, report.ContentSource{Source: source, Kind: kind, Identity: identity, Bytes: int64(len(raw)), Observations: int64(len(proofs))}); e != nil {
		return e
	}
	*p = next
	return nil
}
func (w *Workspace) withContentQueue(ctx context.Context, slot *crawlSlot, run CrawlRun, params queue.CrawlQueueParams, fn func(queue.ContentMaintenance) error) error {
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if slot.supervisor != nil && slot.supervisor.runID == run.ID && slot.supervisor.control != nil {
		c := slot.supervisor.control
		c.storageMu.RLock()
		defer c.storageMu.RUnlock()
		c.mu.Lock()
		prepared := c.prepared
		c.mu.Unlock()
		if prepared != nil {
			for _, resource := range prepared.resources {
				if candidate, ok := resource.(interface{ ContentQueuePath() string }); ok && candidate.ContentQueuePath() == params.Path {
					store, ok := resource.(queue.ContentMaintenance)
					if !ok {
						return fmt.Errorf("queue does not support content maintenance")
					}
					return fn(store)
				}
			}
		}
	}
	if _, e := os.Stat(params.Path); os.IsNotExist(e) {
		return nil
	} else if e != nil {
		return e
	}
	q, e := queue.NewCrawlQueue(params)
	if e != nil {
		return e
	}
	result := fn(q.(queue.ContentMaintenance))
	closeErr := q.(interface{ Close() error }).Close()
	if result != nil {
		return result
	}
	return closeErr
}
func (w *Workspace) prepareContentQueues(ctx context.Context, r *CrawlRecord, slot *crawlSlot, run CrawlRun, app config.Application, ledger *report.Store, p *textPreparation, op *Operation) error {
	p.Phase = "preparing_queues"
	return w.walkContentQueues(ctx, r, slot, run, app, func(source, kind string, raw []byte, replace func([]byte) error) error {
		if e := w.prepareContentDocument(ctx, ledger, p, app, source, kind, raw); e != nil {
			return e
		}
		return nil
	})
}
func (w *Workspace) walkContentQueues(ctx context.Context, r *CrawlRecord, slot *crawlSlot, run CrawlRun, app config.Application, visit func(string, string, []byte, func([]byte) error) error) error {
	root := w.runRoot(r.ID, run.ID)
	for _, resource := range app.Resources {
		if e := ctx.Err(); e != nil {
			return e
		}
		switch resource.Type {
		case "file_queue":
			var params queue.FileQueueParams
			if e := json.Unmarshal(resource.Parameters, &params); e != nil {
				return e
			}
			for _, dir := range []string{params.Path, params.DlqPath} {
				if dir == "" {
					continue
				}
				if e := ownedContentPath(root, dir); e != nil {
					return e
				}
				if e := queue.WalkStoredFiles(ctx, dir, func(path string, _ os.FileInfo) error {
					raw, e := readContentFile(path)
					if e != nil {
						return e
					}
					return visit(path, "queue_file", raw, func(clean []byte) error {
						return w.protection.GuardPayload(raw, func() error {
							current, e := readContentFile(path)
							if e != nil {
								return e
							}
							if !bytes.Equal(current, raw) {
								return fmt.Errorf("queue file changed before text removal")
							}
							return protection.ReplaceFile(ctx, path, clean)
						})
					})
				}); e != nil {
					return e
				}
			}
		case "crawl_queue":
			params := queue.CrawlQueueParams{MaxAttempts: 3}
			if e := json.Unmarshal(resource.Parameters, &params); e != nil {
				return e
			}
			if e := ownedContentPath(root, params.Path); e != nil {
				return e
			}
			if e := w.withContentQueue(ctx, slot, run, params, func(q queue.ContentMaintenance) error {
				var after []byte
				for {
					batch, cursor, complete, e := q.ReadStoredContent(ctx, after)
					if e != nil {
						return e
					}
					for _, record := range batch {
						source := "queue-db:" + params.Path + ":" + base64.RawURLEncoding.EncodeToString(record.Key)
						if e = visit(source, "queue_db", record.Value, func(clean []byte) error {
							return w.protection.GuardPayload(record.Value, func() error { return q.ReplaceStoredContent(ctx, record.Key, record.Value, clean) })
						}); e != nil {
							return e
						}
					}
					if complete {
						return nil
					}
					after = cursor
				}
			}); e != nil {
				return e
			}
		}
	}
	return nil
}
