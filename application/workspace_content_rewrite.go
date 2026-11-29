package application

import (
	"bufio"
	"context"
	"crypto/sha256"
	"fmt"
	"io"

	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/history"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
)

type contentReceiptReader struct {
	ctx         context.Context
	ledger      *report.Store
	job, source string
	cursor      int64
	batch       []report.ContentReceipt
}

func (r *contentReceiptReader) next() (content.Comparison, error) {
	if len(r.batch) == 0 {
		batch, e := r.ledger.ContentReceiptPage(r.ctx, r.job, r.source, r.cursor)
		if e != nil {
			return content.Comparison{}, e
		}
		if len(batch) == 0 {
			return content.Comparison{}, io.EOF
		}
		r.batch = batch
	}
	result := r.batch[0]
	r.batch = r.batch[1:]
	r.cursor = result.Position
	return result.Proof, nil
}
func verifyRewrittenHistory(ctx context.Context, path, job string, ledger *report.Store, fields []string) error {
	f, e := history.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	receipts := contentReceiptReader{ctx: ctx, ledger: ledger, job: job, source: path, cursor: -1}
	reader := bufio.NewReaderSize(f, 64<<10)
	for {
		if e = ctx.Err(); e != nil {
			return e
		}
		line, readErr := history.ReadLine(reader)
		if readErr != nil && readErr != io.EOF {
			return readErr
		}
		if len(line) > 0 {
			proof, e := receipts.next()
			if e != nil {
				return fmt.Errorf("rewritten history has extra records: %w", e)
			}
			if e = content.VerifyRemoved(line, proof, fields...); e != nil {
				return e
			}
		}
		if readErr == io.EOF {
			break
		}
	}
	_, e = receipts.next()
	if e != io.EOF {
		if e != nil {
			return e
		}
		return fmt.Errorf("rewritten history has missing records")
	}
	return nil
}

// rewritePreparedHistory never reinterprets an edited source as a new baseline.
// A failed/cancelled pass leaves its original generation readable. A crash after
// commit is recognized by ordered receipt verification on the next attempt.
func rewritePreparedHistory(ctx context.Context, path, job string, ledger *report.Store, settings repetition.Settings, p *protection.Policy, fields []string, progress func(int64) error) error {
	if e := verifyRewrittenHistory(ctx, path, job, ledger, fields); e == nil {
		return nil
	}
	fence := p.WriteFence()
	receipts := contentReceiptReader{ctx: ctx, ledger: ledger, job: job, source: path, cursor: -1}
	var records int64
	e := p.GuardMany(nil, func() error {
		return history.Rewrite(ctx, path, func(raw []byte) ([]byte, bool, error) {
			if e := ctx.Err(); e != nil {
				return nil, false, e
			}
			proof, e := receipts.next()
			if e != nil {
				return nil, false, fmt.Errorf("unprepared historical record: %w", e)
			}
			clean, e := content.RemoveVerified(raw, proof, settings, p, fields...)
			if e != nil {
				return nil, false, e
			}
			records++
			if progress != nil {
				if e = progress(records); e != nil {
					return nil, false, e
				}
			}
			return clean, true, nil
		}, func() error {
			if e := ctx.Err(); e != nil {
				return e
			}
			if _, e := receipts.next(); e != io.EOF {
				if e != nil {
					return e
				}
				return fmt.Errorf("historical record missing before rewrite")
			}
			return fence()
		})
	})
	if e != nil {
		return e
	}
	return verifyRewrittenHistory(ctx, path, job, ledger, fields)
}
func verifyOriginalOrRemovedHistory(ctx context.Context, path, job string, ledger *report.Store, settings repetition.Settings, p *protection.Policy, fields []string) error {
	f, e := history.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	reader := bufio.NewReaderSize(f, 64<<10)
	receipts := contentReceiptReader{ctx: ctx, ledger: ledger, job: job, source: path, cursor: -1}
	for {
		if e = ctx.Err(); e != nil {
			return e
		}
		line, readErr := history.ReadLine(reader)
		if readErr != nil && readErr != io.EOF {
			return readErr
		}
		if len(line) > 0 {
			proof, e := receipts.next()
			if e != nil {
				return fmt.Errorf("unprepared historical observation: %w", e)
			}
			if fmt.Sprintf("%x", sha256.Sum256(line)) != proof.InputSHA256 {
				if e = content.VerifyRemoved(line, proof, fields...); e != nil {
					return e
				}
			}
		}
		if readErr == io.EOF {
			break
		}
	}
	_, e = receipts.next()
	if e != io.EOF {
		if e != nil {
			return e
		}
		return fmt.Errorf("historical observation missing")
	}
	return nil
}
