package delivery

// Private pipeline screen: independent per-site journals, unchanged Queue and
// worker messages. This has the same unfinished cleanup/reclamation limitations
// as Hub and must not be enabled for external crawling.
import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types"
)

type ShardedQueue struct {
	children     []*Queue
	channel      chan types.Message
	stop, closed chan struct{}
	stopped      atomic.Bool
	forwards     []<-chan struct{}
}

func Sharded(hubs []*Hub, name string, max, maxAttempts int, policy *protection.Policy) (*ShardedQueue, error) {
	if len(hubs) != 1 && len(hubs) != 2 && len(hubs) != 4 && len(hubs) != 8 {
		return nil, errors.New("invalid journal shard count")
	}
	if max != 0 {
		return nil, errors.New("sharded diagnostic requires unlimited existing pipeline queues; bounded global admission not implemented")
	}
	q := &ShardedQueue{channel: make(chan types.Message), stop: make(chan struct{}), closed: make(chan struct{})}
	for _, hub := range hubs {
		child, err := hub.Queue(name, 0, maxAttempts, policy)
		if err != nil {
			for _, c := range q.children {
				_ = c.Stop()
			}
			return nil, err
		}
		q.children = append(q.children, child)
	}
	for i, child := range q.children {
		done := make(chan struct{})
		q.forwards = append(q.forwards, done)
		go func(index int, c *Queue) {
			defer close(done)
			for {
				select {
				case m := <-c.channel:
					m.DeliveryID = strconv.Itoa(index) + ":" + m.DeliveryID
					select {
					case q.channel <- m:
					case <-q.stop:
						return
					}
				case <-q.stop:
					return
				}
			}
		}(i, child)
	}
	return q, nil
}
func (q *ShardedQueue) route(m types.Message) int {
	var raw struct {
		URI string `json:"uri"`
	}
	_ = json.Unmarshal(m.Message, &raw)
	key := site.Key(raw.URI)
	if key == "" {
		key = m.ID
	}
	hash := uint64(14695981039346656037)
	for i := 0; i < len(key); i++ {
		hash ^= uint64(key[i])
		hash *= 1099511628211
	}
	return int(hash&4095) % len(q.children)
}
func (q *ShardedQueue) delivery(m types.Message) (*Queue, types.Message, error) {
	parts := strings.SplitN(m.DeliveryID, ":", 2)
	if len(parts) != 2 {
		return nil, m, ErrStale
	}
	index, err := strconv.Atoi(parts[0])
	if err != nil || index < 0 || index >= len(q.children) || parts[1] == "" {
		return nil, m, ErrStale
	}
	m.DeliveryID = parts[1]
	return q.children[index], m, nil
}
func (q *ShardedQueue) Prepare() error                 { return nil }
func (q *ShardedQueue) GetChannel() chan types.Message { return q.channel }
func (q *ShardedQueue) Start() error {
	for _, c := range q.children {
		if err := c.Start(); err != nil {
			return err
		}
	}
	return nil
}
func (q *ShardedQueue) Stop() error {
	if !q.stopped.CompareAndSwap(false, true) {
		<-q.closed
		return nil
	}
	close(q.stop)
	var err error
	for _, c := range q.children {
		err = errors.Join(err, c.Stop())
	}
	for _, done := range q.forwards {
		<-done
	}
	close(q.closed)
	return err
}
func (q *ShardedQueue) Close() error { return q.Stop() }
func (q *ShardedQueue) Put(m types.Message, priority int) error {
	return q.PutContext(context.Background(), m, priority)
}
func (q *ShardedQueue) PutContext(ctx context.Context, m types.Message, priority int) error {
	return q.children[q.route(m)].PutContext(ctx, m, priority)
}
func (q *ShardedQueue) EndTransaction(m types.Message, success bool) error {
	c, local, err := q.delivery(m)
	if err != nil {
		return err
	}
	return c.EndTransaction(local, success)
}
func (q *ShardedQueue) LoadOutputs(m types.Message) ([]types.Message, bool, error) {
	c, local, err := q.delivery(m)
	if err != nil {
		return nil, false, err
	}
	return c.LoadOutputs(local)
}
func (q *ShardedQueue) SaveOutputs(m types.Message, outputs []types.Message) error {
	c, local, err := q.delivery(m)
	if err != nil {
		return err
	}
	return c.SaveOutputs(local, outputs)
}
func (q *ShardedQueue) CommitDelivery(ctx context.Context, input types.Message, outputs []types.Message, outbox queue.Queue, priority int) (bool, error) {
	c, local, err := q.delivery(input)
	if err != nil {
		return false, err
	}
	var destination queue.Queue
	if outbox != nil {
		target, ok := outbox.(*ShardedQueue)
		if !ok || len(target.children) != len(q.children) {
			return false, nil
		}
		index, _ := strconv.Atoi(strings.SplitN(input.DeliveryID, ":", 2)[0])
		for _, out := range outputs {
			if target.route(out) != index {
				return false, nil
			}
		}
		destination = target.children[index]
	}
	return c.CommitDelivery(ctx, local, outputs, destination, priority)
}
func (q *ShardedQueue) Counts() (map[string]int64, error) {
	result := map[string]int64{}
	for _, c := range q.children {
		counts, err := c.Counts()
		if err != nil {
			return nil, err
		}
		for key, n := range counts {
			result[key] += n
		}
	}
	return result, nil
}
func (q *ShardedQueue) Len() int64 {
	counts, err := q.Counts()
	if err != nil {
		return -1
	}
	return counts["pending"] + counts["leased"]
}
func (q *ShardedQueue) SetContentPolicy(policy queue.ContentPolicy) {
	for _, c := range q.children {
		c.SetContentPolicy(policy)
	}
}
func (q *ShardedQueue) SetProtection(policy *protection.Policy) {
	for _, c := range q.children {
		c.SetProtection(policy)
	}
}
func (q *ShardedQueue) SetFlow(c *flow.Controller) {
	for _, child := range q.children {
		child.SetFlow(c)
	}
}
func (q *ShardedQueue) LastError() string {
	for i, c := range q.children {
		if err := c.LastError(); err != "" {
			return fmt.Sprintf("journal shard %d: %s", i, err)
		}
	}
	return ""
}
func (q *ShardedQueue) Performance() map[string]int64 {
	result := map[string]int64{}
	for _, c := range q.children {
		for key, n := range c.Performance() {
			result[key] += n
		}
	}
	return result
}
func (q *ShardedQueue) PurgeMatching(context.Context, func(string) bool) error {
	return errors.New("sharded journal diagnostic cleanup is incomplete")
}
func (q *ShardedQueue) VerifyNoMatches(context.Context, func(string) bool) error {
	return errors.New("sharded journal diagnostic cleanup is incomplete")
}
