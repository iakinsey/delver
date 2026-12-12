package originfrontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

// Both ordinary discovery and the bounded migration path use the same durable
// page append and resident ownership publication. There is no batching timer or
// additional receipt/index format.
func (q *PagedQueue) commitPageDiscoveries(ctx context.Context, node int, group []readyCommand) (int, error) {
	if len(group) == 0 {
		return 0, nil
	}
	work := make([]Work, len(group))
	var refs []string
	for i, put := range group {
		work[i] = put.work
		work[i].MessageID = put.msg.ID
		refs = append(refs, work[i].URL, work[i].Source, work[i].Scope)
		refs = append(refs, nativeMetadataURLs(work[i].Extra)...)
	}
	raw, err := json.Marshal(work)
	if err != nil {
		return 0, err
	}
	digest := sha256.Sum256(raw)
	_, err = q.backends[node].Append(ctx, fmt.Sprintf("discovery-%x", digest), work)
	if err == nil {
		err = q.options.Policy.GuardMany(refs, func() error { return q.owners[node].call(ctx, readyCommand{kind: "remember_pending", puts: group}).err })
	}
	if errors.Is(err, protection.ErrBlocked) {
		err = protection.ErrChanged
	}
	return len(work), err
}

// DiscoverMigrationPage examines at most 128 inputs but admits at most capacity
// new records. Its consumed prefix includes skipped duplicates and ends before
// the first eligible record that cannot fit. The source acknowledges only that
// prefix after success. Worker/queue interfaces remain unchanged.
func (q *PagedQueue) DiscoverMigrationPage(ctx context.Context, requests []message.FetcherRequest, capacity int) (consumed, admitted int, err error) {
	if len(requests) > 128 || capacity < 1 || capacity > 128 {
		return 0, 0, errors.New("migration discovery requires at most 128 inputs and capacity 1–128")
	}
	groups := make([][]readyCommand, len(q.owners))
	for i, request := range requests {
		put, allowed, e := q.preparePageDiscovery(ctx, request, types.Message{})
		if e != nil {
			return 0, 0, e
		}
		if !allowed {
			continue
		}
		put.migrationPosition = i
		node := q.ownerIndex(put.work.Site)
		groups[node] = append(groups[node], put)
	}
	type result struct {
		node, n int
		answer  readyAnswer
		err     error
	}
	done := make(chan result, len(groups))
	started := 0
	for node, group := range groups {
		if len(group) == 0 {
			continue
		}
		started++
		go func(node int, group []readyCommand) {
			done <- result{node: node, answer: q.filterPageDiscoveries(ctx, node, group)}
		}(node, group)
	}
	eligible := make([]readyCommand, len(requests))
	present := make([]bool, len(requests))
	for i := 0; i < started; i++ {
		r := <-done
		err = errors.Join(err, r.answer.err)
		for _, put := range r.answer.puts {
			eligible[put.migrationPosition], present[put.migrationPosition] = put, true
		}
	}
	if err != nil {
		return 0, 0, err
	}
	groups = make([][]readyCommand, len(q.owners))
	selected := 0
	consumed = len(requests)
	for i, put := range eligible {
		if !present[i] {
			continue
		}
		if selected == capacity {
			consumed = i
			break
		}
		node := q.ownerIndex(put.work.Site)
		groups[node] = append(groups[node], put)
		selected++
	}
	started = 0
	for node, group := range groups {
		if len(group) == 0 {
			continue
		}
		started++
		go func(node int, group []readyCommand) {
			n, e := q.commitPageDiscoveries(ctx, node, group)
			done <- result{node: node, n: n, err: e}
		}(node, group)
	}
	for i := 0; i < started; i++ {
		r := <-done
		admitted += r.n
		err = errors.Join(err, r.err)
	}
	q.signal()
	return consumed, admitted, err
}
