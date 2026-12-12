package frontiercodec

import (
	"bytes"
	"container/heap"
	"context"
	"encoding/json"
	"errors"
	"sync"
)

// HeadScan belongs to one admission pass. The caller starts a new pass when
// admission availability changes, or after reaching End. Cursors are exclusive
// keys rather than offsets, so deletion of a consumed head cannot skip its next
// sibling. Ownership epochs prevent resuming a pass against a moved shard.
type HeadScan struct {
	Class    int
	Strategy string
	Owners   []Owner
	After    [][]byte
}

type OwnedHead struct {
	Owner Owner
	Head  Head
}

type HeadSelection struct {
	Heads    []OwnedHead
	Next     HeadScan
	Examined int
	End      bool
}

func validHeadStream(class int, strategy string) bool {
	return class >= 0 && class < 4 && (strategy == "b" || strategy == "d" || strategy == "h" || strategy == "t")
}

func (l *Lab) StartHeadScan(class int, strategy string) (HeadScan, error) {
	if !validHeadStream(class, strategy) {
		return HeadScan{}, errors.New("invalid scheduling stream")
	}
	l.manifestMu.Lock()
	defer l.manifestMu.Unlock()
	if l.manifest.Engine == "sqlite" {
		return HeadScan{}, errors.New("KV head merge does not support normalized SQLite")
	}
	return HeadScan{Class: class, Strategy: strategy, Owners: append([]Owner(nil), l.manifest.Owners...), After: make([][]byte, len(l.shards))}, nil
}

func (l *Lab) StartReservedScan() (HeadScan, error) {
	l.manifestMu.Lock()
	defer l.manifestMu.Unlock()
	if l.manifest.Engine == "sqlite" {
		return HeadScan{}, errors.New("normalized SQLite reserved directory not implemented")
	}
	return HeadScan{Class: -1, Strategy: "v", Owners: append([]Owner(nil), l.manifest.Owners...), After: make([][]byte, len(l.shards))}, nil
}

func (l *Lab) StartActiveScan() (HeadScan, error) {
	scan, err := l.StartReservedScan()
	scan.Class = -2
	scan.Strategy = "a"
	return scan, err
}

type shardHeadPage struct {
	rows []Record
	err  error
}
type mergePosition struct{ shard, row int }
type headMerge struct {
	positions []mergePosition
	pages     []shardHeadPage
}

func (h headMerge) Len() int { return len(h.positions) }
func (h headMerge) Less(i, j int) bool {
	a, b := h.positions[i], h.positions[j]
	return bytes.Compare(h.pages[a.shard].rows[a.row].Key, h.pages[b.shard].rows[b.row].Key) < 0
}
func (h headMerge) Swap(i, j int)       { h.positions[i], h.positions[j] = h.positions[j], h.positions[i] }
func (h *headMerge) Push(v interface{}) { h.positions = append(h.positions, v.(mergePosition)) }
func (h *headMerge) Pop() interface{} {
	n := len(h.positions) - 1
	v := h.positions[n]
	h.positions = h.positions[:n]
	return v
}

// SelectHeadPass merges at most 128 visited heads globally, independently of
// retained URL history. Each physical shard reads small compact directory
// pages from committed snapshots, refilling only as the merge consumes them without taking its writer lock. Admission is
// tested serially before any URL payload is loaded. Rejected origins advance the
// pass, so a busy prefix cannot repeatedly hide ready sibling origins.
//
// These are selection hints, not reservations. The existing publication commit
// must revalidate generation, protection and broker capacity. Global capacity
// and class shares remain the caller's responsibility; limit is global, never
// multiplied by the physical shard count.
func (l *Lab) SelectHeadPass(ctx context.Context, scan HeadScan, limit int, admit func(string) bool, visitBudgets ...int) (HeadSelection, error) {
	// A bounded streaming merge needs a head from every shard, not128 rows
	// from every shard. Refill an exhausted page before considering other heads
	// so a shard with many early keys retains its proper global ordering.
	return l.selectHeadPassPage(ctx, scan, limit, admit, min(16, max(4, limit)), visitBudgets...)
}

func (l *Lab) selectHeadPassPage(ctx context.Context, scan HeadScan, limit int, admit func(string) bool, pageSize int, visitBudgets ...int) (HeadSelection, error) {
	var result HeadSelection
	visitLimit := 128
	if len(visitBudgets) > 1 {
		return result, errorsLimit
	}
	if len(visitBudgets) == 1 {
		visitLimit = visitBudgets[0]
		if visitLimit < 1 || visitLimit > 128 {
			return result, errorsLimit
		}
	}
	reserved := scan.Class == -1 && scan.Strategy == "v"
	active := scan.Class == -2 && scan.Strategy == "a"
	if !validHeadStream(scan.Class, scan.Strategy) && !reserved && !active || limit < 1 || limit > 128 || pageSize < 1 || pageSize > 128 || admit == nil || len(scan.Owners) != len(l.shards) || len(scan.After) != len(l.shards) {
		return result, errors.New("invalid bounded shard-head pass")
	}
	result.Next = scan
	result.Next.Owners = append([]Owner(nil), scan.Owners...)
	result.Next.After = make([][]byte, len(scan.After))
	for i, after := range scan.After {
		result.Next.After[i] = append([]byte(nil), after...)
	}
	prefix := append([]byte("head/"), byte(scan.Class), scan.Strategy[0])
	if reserved {
		prefix = []byte("native/reserved/")
	}
	if active {
		prefix = []byte("native/active/")
	}
	pages := make([]shardHeadPage, len(l.shards))
	var wait sync.WaitGroup
	for i, owner := range scan.Owners {
		if owner.Shard != i {
			return HeadSelection{}, ErrStaleOwner
		}
		if after := scan.After[i]; len(after) > 0 && !bytes.HasPrefix(after, prefix) {
			return HeadSelection{}, errors.New("seek cursor belongs to another scheduling stream")
		}
	}
	for i, owner := range scan.Owners {
		wait.Add(1)
		go func(i int, owner Owner) {
			defer wait.Done()
			pages[i].err = l.WithReadView(ctx, owner, func(v Reader) error {
				var err error
				pages[i].rows, err = v.Scan(ctx, prefix, scan.After[i], pageSize)
				return err
			})
		}(i, owner)
	}
	wait.Wait()
	h := headMerge{pages: pages}
	for i, page := range pages {
		if page.err != nil {
			return HeadSelection{}, page.err
		}
		if len(page.rows) > 0 {
			h.positions = append(h.positions, mergePosition{shard: i})
		}
	}
	heap.Init(&h)
	for h.Len() > 0 && result.Examined < visitLimit && len(result.Heads) < limit {
		if err := ctx.Err(); err != nil {
			return HeadSelection{}, err
		}
		p := heap.Pop(&h).(mergePosition)
		r := pages[p.shard].rows[p.row]
		var head Head
		if err := json.Unmarshal(r.Value, &head); err != nil {
			return HeadSelection{}, err
		}
		if head.ID <= 0 || head.Origin == "" || head.Site == "" {
			return HeadSelection{}, errors.New("invalid committed origin head")
		}
		owner, err := l.routeCapturedSite(head.Site)
		if err != nil || owner != scan.Owners[p.shard] {
			return HeadSelection{}, ErrStaleOwner
		}
		result.Examined++
		result.Next.After[p.shard] = append(result.Next.After[p.shard][:0], r.Key...)
		if admit(head.Origin) {
			result.Heads = append(result.Heads, OwnedHead{scan.Owners[p.shard], head})
		}
		p.row++
		if p.row < len(pages[p.shard].rows) {
			heap.Push(&h, p)
		} else if len(pages[p.shard].rows) == pageSize && result.Examined < visitLimit && len(result.Heads) < limit {
			// Preserve the heap invariant: the next head of this shard must
			// be known before choosing any other shard's larger key. Only
			// consumed keys advance the returned durable seek cursor.
			var next []Record
			if err := l.WithReadView(ctx, scan.Owners[p.shard], func(v Reader) error {
				var err error
				next, err = v.Scan(ctx, prefix, result.Next.After[p.shard], pageSize)
				return err
			}); err != nil {
				return HeadSelection{}, err
			}
			pages[p.shard].rows = next
			if len(next) > 0 {
				heap.Push(&h, mergePosition{shard: p.shard})
			}
		}
	}
	result.End = h.Len() == 0
	if result.End {
		for _, page := range pages {
			if len(page.rows) == pageSize {
				result.End = false
				break
			}
		}
	}
	return result, nil
}

func (l *Lab) routeCapturedSite(site string) (Owner, error) {
	l.manifestMu.Lock()
	defer l.manifestMu.Unlock()
	return l.manifest.RouteCanonicalSite(site)
}
