package frontiercodec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/url"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/site"
)

// ImportReplayOrigin preserves owner-exported pacing and failure state. It is
// an explicit offline migration step, not a request to reset a running origin.
// Its receipt rejects a different source record rather than overwriting work
// completed after activation. The caller supplies the current protection fence.
func (l *Lab) ImportReplayOrigin(ctx context.Context, row frontier.ReplayOriginRecord, source string, fence func(func() error) error) error {
	u, err := url.Parse(row.Origin)
	if err != nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") || row.ID == 0 || row.Failures < 0 || row.ReadyAt < 0 || site.Key(row.Origin) != row.Site || fence == nil || len(source) != 64 {
		return errors.New("invalid captured origin or migration fence")
	}
	owner, err := l.routeCapturedSite(row.Site)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(struct {
		Source string
		Origin frontier.ReplayOriginRecord
	}{source, row})
	if err != nil {
		return err
	}
	digest := sha256.Sum256(raw)
	key := append([]byte("native/origin-import/"), originID(row.Origin)...)
	return fence(func() error {
		return l.WithOwner(owner, func(e Engine) error {
			previous, err := e.Get(ctx, key)
			if err == nil {
				if !bytes.Equal(previous, digest[:]) {
					return errors.New("origin import replay changed source")
				}
				return nil
			}
			if !errors.Is(err, ErrNotFound) {
				return err
			}
			// An already running native origin cannot be overwritten by an old capture.
			if _, err = e.Get(ctx, delayKey(row.Origin)); err == nil {
				return errors.New("origin already has native pacing state")
			} else if !errors.Is(err, ErrNotFound) {
				return err
			}
			buffer := newBufferedEngine(e)
			if err = (HotCold{buffer}).DelayOrigin(ctx, row.Origin, row.ReadyAt); err != nil {
				return err
			}
			failures, err := json.Marshal(row.Failures)
			if err != nil {
				return err
			}
			captured, err := json.Marshal(row)
			if err != nil {
				return err
			}
			if err = buffer.Commit(ctx, []Mutation{
				{Record: Record{key, digest[:]}},
				{Record: Record{append([]byte("native/failures/"), originID(row.Origin)...), failures}},
				{Record: Record{append([]byte("native/origin-capture/"), originID(row.Origin)...), captured}},
			}); err != nil {
				return err
			}
			return buffer.Flush(ctx)
		})
	})
}
