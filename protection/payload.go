package protection

import (
	"encoding/json"
	"errors"
	"strings"
)

func PayloadURLs(raw json.RawMessage) []string {
	var p struct {
		URI       string `json:"uri"`
		Effective string `json:"effective_uri"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return nil
	}
	out := []string{}
	for _, s := range []string{p.URI, p.Effective} {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}
func (p *Policy) CheckPayload(raw json.RawMessage) error {
	if p == nil {
		return nil
	}
	if e := p.HealthError(); e != nil {
		return e
	}
	for _, u := range PayloadURLs(raw) {
		if e := p.Check(u); e != nil {
			return e
		}
	}
	return nil
}
func (p *Policy) GuardPayload(raw json.RawMessage, fn func() error) error {
	e := p.GuardMany(PayloadURLs(raw), fn)
	if errors.Is(e, ErrBlocked) {
		return nil
	}
	return e
}

func (p *Policy) SanitizePayload(raw json.RawMessage) (json.RawMessage, error) {
	if p == nil {
		return raw, nil
	}
	index := p.current.Load()
	if index == nil || len(index.domains)+len(index.urls)+len(index.quarantines) == 0 {
		return raw, nil
	}
	match := payloadDestinationMatcher(index)
	clean, _, e := SanitizeJSON(raw, match)
	return clean, e
}

// Memoization belongs to one immutable-policy traversal. It cannot authorize a
// later write or survive a policy change. Bound both keys and retained bytes;
// arbitrary large diagnostic strings never enlarge this working cache.
func payloadDestinationMatcher(index *policyIndex) func(string) bool {
	cache := make(map[string]bool)
	bytes := 0
	return func(raw string) bool {
		raw = strings.TrimSpace(raw)
		if len(raw) < 7 || !(strings.EqualFold(raw[:7], "http://") || len(raw) >= 8 && strings.EqualFold(raw[:8], "https://")) {
			return false
		}
		if found, ok := cache[raw]; ok {
			return found
		}
		u, err := normalizedLocation(raw, true)
		found := err == nil && len(matchLocation(u, index)) > 0
		if len(cache) < 256 && len(raw) <= (64<<10)-bytes {
			cache[raw] = found
			bytes += len(raw)
		}
		return found
	}
}

// DestinationPayloadFilter pins the destination policy for a bounded read.
// Callers must fence publication with GuardDestinationDigest. The matcher is
// private to the read and must not be shared between goroutines.
func (p *Policy) DestinationPayloadFilter() (string, func(string) bool, error) {
	if p == nil {
		return "", func(string) bool { return false }, nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	index := p.current.Load()
	if p.storeError != nil || index == nil || index.unavailable {
		return "", nil, ErrUnavailable
	}
	return p.destinationDigestLocked(), payloadDestinationMatcher(index), nil
}
