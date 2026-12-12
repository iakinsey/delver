// Package crawler connects the independent frontier to standard Delver workers
// and queues. It intentionally does not implement the old FrontierStore API.
package crawler

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/originfrontier/capture"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/util"
)

type Choice struct {
	Node int
	Work next.Work
}
type Service struct {
	nodes      []*next.Actor
	limits     []int
	policy     *protection.Policy
	extensions []string
}

func NewRAMDiagnostic(cores []*next.Core, policy *protection.Policy, maxPending int, extensions []string) (*Service, error) {
	n := len(cores)
	if n != 1 && n != 2 && n != 4 && n != 8 {
		return nil, errors.New("unsupported owner count")
	}
	if policy == nil || maxPending < 1 {
		return nil, errors.New("protection and pending budget required")
	}
	total := 0
	for _, c := range cores {
		total += c.Len()
	}
	if total > maxPending {
		return nil, errors.New("captured work exceeds configured pending budget")
	}
	s := &Service{policy: policy, extensions: append([]string(nil), extensions...)}
	spare := maxPending - total
	for i, c := range cores {
		limit := c.Len() + spare/n
		if i < spare%n {
			limit++
		}
		if limit == 0 {
			limit = -1
		}
		s.limits = append(s.limits, limit)
		s.nodes = append(s.nodes, next.NewActorFromCore(c, 32))
	}
	return s, nil
}
func Normalize(raw, base string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	if base != "" {
		b, err := url.Parse(base)
		if err != nil {
			return "", err
		}
		u = b.ResolveReference(u)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.Fragment = ""
	if u.User != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", errors.New("invalid crawl URL")
	}
	if u.Path == "" {
		u.Path = "/"
	}
	return u.String(), nil
}
func (s *Service) Discover(ctx context.Context, requests []message.FetcherRequest, explicit bool) (int, error) {
	total := 0
	for _, r := range requests {
		uri, err := Normalize(r.URI, "")
		if err != nil {
			return total, err
		}
		if util.URLFileExcluded(uri, s.extensions) {
			continue
		}
		if err = s.policy.Check(uri); errors.Is(err, protection.ErrBlocked) {
			continue
		} else if err != nil {
			return total, err
		}
		child, done, err := s.policy.Begin(ctx, uri)
		if errors.Is(err, protection.ErrBlocked) {
			continue
		}
		if err != nil {
			return total, err
		}
		parsed, _ := url.Parse(uri)
		canonical := site.Key(uri)
		node := capture.Owner(canonical, len(s.nodes))
		work := next.Work{URL: uri, Origin: parsed.Scheme + "://" + parsed.Host, Site: canonical, Source: r.Origin, Scope: r.ScopeRoot, Depth: r.Depth, Hops: r.Hops}
		for _, source := range []*string{&work.Source, &work.Scope} {
			if *source != "" {
				if e := s.policy.Check(*source); errors.Is(e, protection.ErrBlocked) {
					*source = ""
				} else if e != nil {
					done()
					return total, e
				}
			}
		}
		added, err := s.nodes[node].DiscoverBounded(child, []next.Work{work}, s.limits[node], explicit)
		done()
		total += added
		if err != nil {
			return total, err
		}
	}
	return total, nil
}
func (s *Service) Plan(ctx context.Context, strategy next.Strategy, limit int, availability next.Availability) ([]Choice, error) {
	if limit < 1 || limit > 128 {
		return nil, errors.New("publication limit must be 1–128")
	}
	var all []Choice
	for i, node := range s.nodes {
		work, err := node.Plan(ctx, strategy, limit, availability)
		if err != nil {
			return nil, err
		}
		for _, w := range work {
			all = append(all, Choice{Node: i, Work: w})
		}
	}
	return all, nil
}
func (s *Service) Consume(ctx context.Context, choices []Choice, remember bool) error {
	byNode := make([][]uint64, len(s.nodes))
	observed := make([][]next.Work, len(s.nodes))
	for _, choice := range choices {
		if choice.Node < 0 || choice.Node >= len(s.nodes) {
			return errors.New("invalid work owner")
		}
		byNode[choice.Node] = append(byNode[choice.Node], choice.Work.ID)
		observed[choice.Node] = append(observed[choice.Node], choice.Work)
	}
	for i, ids := range byNode {
		if len(ids) == 0 {
			continue
		}
		var err error
		if remember {
			_, err = s.nodes[i].ConsumeObserved(ctx, observed[i])
		} else {
			_, err = s.nodes[i].Remove(ctx, ids)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
func (s *Service) Reward(ctx context.Context, raw string, useful bool) error {
	canonical := site.Key(raw)
	return s.nodes[capture.Owner(canonical, len(s.nodes))].Reward(ctx, canonical, useful)
}
func (s *Service) Counts() (map[string]int64, error) {
	counts := map[string]int64{"pending_and_active": 0, "known_url_fingerprints": 0}
	for _, node := range s.nodes {
		stats, err := node.Stats(context.Background())
		if err != nil {
			return nil, err
		}
		counts["pending_and_active"] += int64(stats.Pending)
		counts["known_url_fingerprints"] += int64(stats.KnownHashes)
	}
	return counts, nil
}
func (s *Service) FrontierResource() {}
func (s *Service) Close() error {
	var failures []error
	for _, node := range s.nodes {
		failures = append(failures, node.Stop(context.Background()))
	}
	return errors.Join(failures...)
}
func (s *Service) SetProtection(p *protection.Policy) {
	if p != s.policy {
		panic("frontier protection owner changed")
	}
}
func (s *Service) PurgeMatching(context.Context, func(string) bool) error {
	return fmt.Errorf("RAM diagnostic cannot sanitize immutable capture copies; external crawling is prohibited")
}
func (s *Service) VerifyNoMatches(context.Context, func(string) bool) error {
	return errors.New("RAM diagnostic has no complete capture-copy cleanup verifier")
}
