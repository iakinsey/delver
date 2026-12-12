// Package frontiermodel holds the existing durable URL payload and its pure
// decisions. Storage experiments and the production store use the same rules.
package frontiermodel

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/iakinsey/delver/types/message"
)

type Candidate struct {
	Repeated        bool                   `json:"repeated,omitempty"`
	NormalPinned    bool                   `json:"normal_pinned,omitempty"`
	Origins         []int64                `json:"origins,omitempty"`
	ExclusionPolicy string                 `json:"exclusion_policy,omitempty"`
	NextAttempt     int64                  `json:"next_attempt,omitempty"`
	LastFailure     string                 `json:"last_failure,omitempty"`
	Discovered      int64                  `json:"discovered"`
	Request         message.FetcherRequest `json:"request"`
	State           string                 `json:"state"`
	Sequence        int64                  `json:"sequence"`
	Terminal        int64                  `json:"terminal,omitempty"`
}

// CoalescibleDiscovery is exactly the existing early-staging decision. It does
// not apply a better path, reopen an exclusion or consume admission capacity.
func CoalescibleDiscovery(current Candidate, request message.FetcherRequest, exclusionPolicy string) bool {
	return current.State == "excluded" && current.ExclusionPolicy == exclusionPolicy ||
		current.State != "excluded" && (!request.BetterTraversalThan(current.Request) || current.State == "dedup" || current.State == "failed")
}

func Normalize(raw, base string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	if base != "" {
		b, e := url.Parse(base)
		if e != nil {
			return "", e
		}
		u = b.ResolveReference(u)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.Fragment = ""
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return "", fmt.Errorf("invalid crawl URL")
	}
	if (u.Scheme == "http" && u.Port() == "80") || (u.Scheme == "https" && u.Port() == "443") {
		u.Host = u.Hostname()
		if strings.Contains(u.Host, ":") {
			u.Host = "[" + u.Host + "]"
		}
	}
	if u.Path == "" {
		u.Path = "/"
	}
	return u.String(), nil
}

// StateNeutralDiscovery identifies a narrow exact no-op in the existing
// admission reducer. NormalPinned makes MergeSources leave provenance intact;
// Repeated=false makes classification leave priority intact. The caller still
// checks current protection, trap eligibility and retained source references.
// Nonstandard deliveries retain the full admission/recovery path.
func StateNeutralDiscovery(current Candidate, incoming message.FetcherRequest, exclusionPolicy string) bool {
	if !current.NormalPinned || current.Repeated || current.State == "excluded" || incoming.Attempt != 0 || incoming.RequestID != "" || incoming.FrontierGeneration != "" || incoming.QueuedAt != 0 || incoming.Host != "" || incoming.Protocol != "" {
		return false
	}
	return CoalescibleDiscovery(current, incoming, exclusionPolicy)
}
