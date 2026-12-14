package originfrontier

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/url"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/types/message"
)

type nativeHTTPOrigin struct {
	Origin           string
	Failures         int
	Until, ExpiresAt int64
}

func nativeHTTPOriginKey(origin string) []byte {
	sum := sha256.Sum256([]byte(origin))
	return append([]byte("native-http/origin/"), sum[:]...)
}
func decodeNativeHTTPOrigin(raw []byte, origin string) (nativeHTTPOrigin, error) {
	state := nativeHTTPOrigin{Origin: origin}
	parsed, e := url.Parse(origin)
	if e != nil || parsed.User != nil || parsed.Hostname() == "" || parsed.Scheme != "http" && parsed.Scheme != "https" || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return state, errors.New("invalid HTTP origin identity")
	}
	if len(raw) > 0 {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&state); err != nil {
			return state, err
		}
		var trailing interface{}
		if err := decoder.Decode(&trailing); err != io.EOF {
			return state, errors.New("trailing HTTP origin state")
		}

	}
	if state.Origin != origin || state.Failures < 0 || state.Until < 0 || state.ExpiresAt < 0 {
		return state, errors.New("invalid HTTP origin state")
	}
	return state, nil
}
func originReadiness(origin spineOrigin) int64 { return origin.NotBefore }

func applyNativeOriginState(v *spineView, state nativeHTTPOrigin) {
	value, found := v.Origins.Get([]byte(state.Origin))
	if !found {
		return
	}
	origin := value.(spineOrigin)
	before := origin
	origin.Failures, origin.NotBefore, origin.FailureExpires = state.Failures, state.Until, state.ExpiresAt
	origin.CooldownLoaded = true
	if originReadiness(origin) != originReadiness(before) {
		origin.ReadinessEpoch++
	}
	*v = spineReadyDirectories(*v, before, origin)
	v.Origins, _, _ = v.Origins.Insert([]byte(origin.Origin), origin)
}
func (s *SpineStore) restoreNativeOriginStates(v *spineView, refs []SpinePage) error {
	if err := s.restorePatternPriorities(v, refs); err != nil {
		return err
	}
	if s.httpRetryPolicy.Load() == nil {
		return nil
	}
	seen := map[string]bool{}
	for _, ref := range refs {
		if seen[ref.Origin] {
			continue
		}
		seen[ref.Origin] = true
		value, found := v.Origins.Get([]byte(ref.Origin))
		if !found || value.(spineOrigin).CooldownLoaded {
			continue
		}
		raw, err := s.preparedURLValue(v, nativeHTTPOriginKey(ref.Origin))
		if err != nil {
			return err
		}
		state, err := decodeNativeHTTPOrigin(raw, ref.Origin)
		if err != nil {
			return err
		}
		applyNativeOriginState(v, state)
	}
	return nil
}
func nativeOutcomeBackoff(state nativeHTTPOrigin, response message.FetcherResponse, p frontier.RetryPolicy, now int64, failedFor time.Duration) nativeHTTPOrigin {
	if state.ExpiresAt > 0 && state.ExpiresAt <= now {
		state = nativeHTTPOrigin{Origin: state.Origin, Until: state.Until}
	}
	// Preserve the response contract used by the existing frontier: retryable
	// non-storage failures contribute pressure; an explicit success clears it.
	bad := response.Retryable && response.FailureClass != "storage"
	if !bad {
		if response.Success {
			return nativeHTTPOrigin{Origin: state.Origin}
		}
		return state
	}
	if state.Failures < math.MaxInt {
		state.Failures++
	}
	state.ExpiresAt = lifecycleDeadline(now, failedFor)
	if state.Failures >= p.FailureThreshold {
		delay := p.HostCooldown.Value()
		for n := p.FailureThreshold; n < state.Failures && delay < p.HostCooldownMax.Value(); n++ {
			if delay > p.HostCooldownMax.Value()/2 {
				delay = p.HostCooldownMax.Value()
			} else {
				delay *= 2
			}
		}
		state.Until = lifecycleDeadline(now, min(delay, p.HostCooldownMax.Value()))
	}
	return state
}
func (s *SpineStore) setNativeOriginState(v *spineView, batch *pebble.Batch, state nativeHTTPOrigin) error {
	if state.Failures > 0 || state.Until > 0 {
		if err := s.requirePreparedFormat(v, batch, 26); err != nil {
			return err
		}
	}
	key := nativeHTTPOriginKey(state.Origin)
	previous, err := s.preparedURLValue(v, key)
	if err != nil {
		return err
	}
	before, err := decodeNativeHTTPOrigin(previous, state.Origin)
	if err != nil {
		return err
	}
	if nativeOriginExpiry(before) > 0 {
		if err = preparedURLSet(v, batch, nativeOriginExpiryKey(before), nil); err != nil {
			return err
		}
	}
	if nativeOriginExpiry(state) > 0 {
		if err = preparedURLSet(v, batch, nativeOriginExpiryKey(state), []byte(state.Origin)); err != nil {
			return err
		}
	}
	var raw []byte
	if state.Failures > 0 || state.Until > 0 {
		raw, err = json.Marshal(state)
		if err != nil {
			return err
		}
	}
	if err = preparedURLSet(v, batch, key, raw); err != nil {
		return err
	}
	applyNativeOriginState(v, state)
	return nil
}
func (s *SpineStore) prepareNativeOriginOutcome(v *spineView, batch *pebble.Batch, origin string, response message.FetcherResponse, p frontier.RetryPolicy, now int64) error {
	raw, err := s.preparedURLValue(v, nativeHTTPOriginKey(origin))
	if err != nil {
		return err
	}
	before, err := decodeNativeHTTPOrigin(raw, origin)
	if err != nil {
		return err
	}
	var failedFor time.Duration
	if policy := s.lifecyclePolicy.Load(); policy != nil {
		failedFor = policy.FailedFor
	}
	after := nativeOutcomeBackoff(before, response, p, now, failedFor)
	if before == after {
		return nil
	}
	return s.setNativeOriginState(v, batch, after)
}

// Healthy origins never visit the write owner on admission. Only a due recovery
// probe advances its durable spacing, after the execution broker has capacity.
func (s *SpineStore) ClaimOriginProbe(ctx context.Context, work Work) (allowed bool, err error) {
	policy := s.httpRetryPolicy.Load()
	if policy == nil {
		return true, nil
	}
	now := s.clockNow().UnixNano()
	value, found := s.view.Load().Origins.Get([]byte(work.Origin))
	if !found {
		return true, nil
	}
	origin := value.(spineOrigin)
	if origin.NotBefore > now {
		return false, nil
	}
	if origin.FailureExpires > 0 && origin.FailureExpires <= now || origin.Failures < policy.FailureThreshold {
		return true, nil
	}
	err = s.policy.GuardMany([]string{work.URL}, func() error {
		return s.submit(ctx, spineRequest{apply: func(v *spineView, batch *pebble.Batch) error {
			raw, e := s.preparedURLValue(v, nativeHTTPOriginKey(work.Origin))
			if e != nil {
				return e
			}
			state, e := decodeNativeHTTPOrigin(raw, work.Origin)
			if e != nil {
				return e
			}
			now := s.clockNow().UnixNano()
			if state.Until > now {
				return errSpineAlreadyCommitted
			}
			if state.ExpiresAt > 0 && state.ExpiresAt <= now || state.Failures < policy.FailureThreshold {
				allowed = true
				return errSpineAlreadyCommitted
			}
			state.Until = lifecycleDeadline(now, policy.ProbeInterval.Value())
			if e = s.setNativeOriginState(v, batch, state); e != nil {
				return e
			}
			allowed = true
			return nil
		}}).err
	})
	if err != nil {
		allowed = false
	}
	return
}
