package application

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
	"io"
	"sync"
	"time"
)

type storageAudit struct {
	ctx  context.Context
	out  io.Writer
	done chan error
}

func (w *Workspace) StreamStorageAudit(ctx context.Context, cid, rid, id string, revision uint64, out io.Writer) error {
	if id == "" {
		id = string(types.NewV4())
	}
	ctx, cancel := context.WithTimeout(ctx, time.Hour)
	defer cancel()
	stopWorkspace := context.AfterFunc(w.ctx, cancel)
	defer stopWorkspace()
	key := cid + ":" + id
	z, e := gzip.NewWriterLevel(out, gzip.BestSpeed)
	if e != nil {
		return e
	}
	w.mu.Lock()
	r := w.records[cid]
	slot := w.slots[cid]
	if r == nil || slot == nil {
		w.mu.Unlock()
		return fmt.Errorf("crawl required")
	}
	if w.storageAudits == nil {
		w.storageAudits = map[string]*storageAudit{}
	}
	if w.storageAudits[key] != nil {
		w.mu.Unlock()
		return fmt.Errorf("audit already streaming")
	}
	for _, op := range r.Operations {
		if op.ID == id {
			w.mu.Unlock()
			return fmt.Errorf("audit operation exists; use a new ID for a new snapshot")
		}
	}
	writer := &auditStreamWriter{z: z}
	stream := &storageAudit{ctx: ctx, out: writer, done: make(chan error, 1)}
	w.storageAudits[key] = stream
	w.mu.Unlock()
	defer func() { w.mu.Lock(); delete(w.storageAudits, key); w.mu.Unlock() }()
	raw, _ := json.Marshal(maintenanceRequest{RunID: rid, ID: id, Revision: revision})
	if _, e = w.acceptWorkflow(r, slot, "storage_audit", revision, id, Operation{Input: raw}); e != nil {
		return e
	}
	select {
	case e = <-stream.done:
	case <-ctx.Done():
		e = ctx.Err()
		w.mu.Lock()
		for _, op := range r.Operations {
			if op.ID == id && op.Action == "storage_audit" && (op.State == "accepted" || op.State == "running") {
				op.CancelRequested = true
			}
		}
		saveError := w.saveLocked()
		w.mu.Unlock()
		if saveError != nil {
			e = saveError
		}
	}
	if closeErr := writer.finish(e == nil); e == nil {
		e = closeErr
	}
	if e != nil {
		w.mu.Lock()
		for _, op := range r.Operations {
			if op.ID == id && op.Action == "storage_audit" && op.State == "completed" {
				op.State = "failed"
				op.Error = "frontier audit export incomplete"
				if op.Maintenance != nil {
					op.Maintenance.Complete = false
					op.Maintenance.Phase = "export_failed"
				}
			}
		}
		saveError := w.saveLocked()
		w.mu.Unlock()
		if saveError != nil {
			return saveError
		}
	}
	return e
}
func (w *Workspace) executeStorageAudit(r *CrawlRecord, slot *crawlSlot, op *Operation) error {
	var req maintenanceRequest
	if e := json.Unmarshal(op.Input, &req); e != nil {
		return e
	}
	ctx, done, e := w.maintenanceContext(r, op)
	if e != nil {
		return e
	}
	defer done()
	w.mu.Lock()
	stream := w.storageAudits[r.ID+":"+op.ID]
	w.mu.Unlock()
	if stream == nil {
		return errAuditConsumer
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(stream.ctx, cancel)
	defer stop()
	p := MaintenanceProgress{Kind: "storage_audit", JobID: op.ID, RunID: req.RunID, Phase: "snapshot"}
	if e = w.checkpointMaintenance(op, p); e != nil {
		return e
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	var checkpointErr error
	last := time.Time{}
	audit := func(s interface {
		Audit(context.Context, io.Writer, func(int64)) (frontier.AuditSummary, error)
	}, run CrawlRun) error {
		p.RunID = run.ID
		slot.mu.Unlock()
		defer slot.mu.Lock()
		summary, e := s.Audit(ctx, stream.out, func(n int64) {
			p.Offset = n
			p.Records = n
			if time.Since(last) > 2*time.Second {
				checkpointErr = w.checkpointMaintenance(op, p)
				last = time.Now()
				if checkpointErr != nil {
					cancel()
				}
			}
		})
		if e != nil {
			return e
		}
		if checkpointErr != nil {
			return checkpointErr
		}
		p.LogicalSHA256 = summary.LogicalSHA256
		p.Records = summary.LiveKeys
		p.Complete = summary.Complete
		p.Phase = "completed"
		return nil
	}
	handled, e := w.withOriginFrontier(ctx, r, slot, req.RunID, func(owner interface{}, run CrawlRun) error {
		s, ok := owner.(interface {
			Audit(context.Context, io.Writer, func(int64)) (frontier.AuditSummary, error)
		})
		if !ok {
			return fmt.Errorf("native frontier does not support storage audit")
		}
		return audit(s, run)
	})
	if !handled {
		e = w.withRepeatedStore(ctx, r, slot, req.RunID, func(s *frontier.Store, _ *report.Store, run CrawlRun) error { return audit(s, run) })
	}
	if e != nil {
		return e
	}
	return w.checkpointMaintenance(op, p)
}

// The handler can detach a cancelled stream while an accepted operation is
// still queued. No worker may write to its HTTP response after handler return.
type auditStreamWriter struct {
	mu     sync.Mutex
	z      *gzip.Writer
	closed bool
}

func (w *auditStreamWriter) Write(raw []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, context.Canceled
	}
	return w.z.Write(raw)
}
func (w *auditStreamWriter) finish(complete bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	if complete {
		return w.z.Close()
	}
	return nil
}
