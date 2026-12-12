package originfrontier

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"time"
)

// OriginBackoff reuses configured host failure bounds; HTTP retries stay in the
// existing fetch worker/client. No global controller or probe state is added.
type OriginBackoff struct {
	Failures      int
	Base, Maximum time.Duration
}

func (b OriginBackoff) Validate() error {
	if b.Failures < 1 || b.Base <= 0 || b.Maximum < b.Base {
		return errors.New("invalid origin cooldown bounds")
	}
	return nil
}
func (s *OriginStore) applyOriginOutcome(ctx context.Context, tx *sql.Tx, oid int64, outputs []types.Message, b OriginBackoff) (int64, error) {
	var response *message.FetcherResponse
	for _, out := range outputs {
		if out.MessageType != types.FetcherResponseType {
			continue
		}
		var r message.FetcherResponse
		if err := json.Unmarshal(out.Message, &r); err != nil {
			return 0, err
		}
		response = &r
	}
	if response == nil {
		return 0, nil
	}
	var failures int
	var until int64
	if err := tx.QueryRowContext(ctx, "SELECT failures,not_before FROM origins WHERE oid=?", oid).Scan(&failures, &until); err != nil {
		return 0, err
	}
	bad := false
	switch response.FailureClass {
	case "connection", "timeout", "proxy", "body", "http_429", "http_5xx":
		bad = true
	}
	healthy := response.Error == "" && response.HTTPCode >= 100 && response.HTTPCode < 500 && response.HTTPCode != 429
	if !bad && !healthy {
		return until, nil
	}
	nextFailures, nextUntil := failures, until
	if healthy {
		nextFailures, nextUntil = 0, 0
	} else {
		nextFailures++
		if nextFailures >= b.Failures {
			delay := b.Base
			for n := b.Failures; n < nextFailures && delay < b.Maximum; n++ {
				if delay > b.Maximum/2 {
					delay = b.Maximum
				} else {
					delay *= 2
				}
			}
			if response.RetryAfterMS > 0 {
				delay = max(delay, time.Duration(response.RetryAfterMS)*time.Millisecond)
			}
			delay = min(delay, b.Maximum)
			nextUntil = time.Now().Add(delay).UnixNano()
		}
	}
	if nextFailures != failures || nextUntil != until {
		if _, err := tx.ExecContext(ctx, "UPDATE origins SET failures=?,not_before=? WHERE oid=?", nextFailures, nextUntil, oid); err != nil {
			return 0, err
		}
	}
	return nextUntil, nil
}
func (s *OriginStore) wakeReadyOrigins(ctx context.Context, now time.Time) error {
	var next int64
	err := s.read.QueryRowContext(ctx, "SELECT not_before FROM origins WHERE pending>0 AND not_before>0 ORDER BY not_before,oid LIMIT 1").Scan(&next)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if next > now.UnixNano() {
		return nil
	}
	_, err = s.WakeDue(ctx, now, 128)
	return err
}
