package originfrontier

import (
	"context"
	"errors"
)

var ErrClosed = errors.New("frontier owner stopped")

type query struct {
	strategy      Strategy
	limit         int
	credits       map[string]int
	defaultCredit []int
}
type reward struct {
	site   string
	useful bool
}
type command struct {
	expected map[uint64]Work
	force    bool
	limit    int
	consume  []uint64
	auto     bool
	find     *string
	stats    bool
	ctx      context.Context
	offer    *Work
	window   *query
	remove   []uint64
	reward   *reward
	stop     bool
	response chan answer
}
type answer struct {
	view  *View
	stats Stats
	work  []Work
	added int
	err   error
}
type frameCost struct {
	sequence     uint64
	units, bytes int
}

// Actor exclusively owns its Core. Read commands have their own lane so the
// owner can serve them while its independent I/O pump is syncing/backpressured.
// Mutation acknowledgments may precede fsync, within explicit bounded credits.
// This incomplete experiment is not a production crawler resource.
type Actor struct {
	in, reads chan command
	done      chan struct{}
	failure   error
}

func NewActor(mailbox int) *Actor { return startActor(mailbox, NewCore(), nil, JournalOptions{}, 0) }
func OpenActor(path string, mailbox int, options JournalOptions) (*Actor, error) {
	options, err := defaultJournalOptions(options)
	if err != nil {
		return nil, err
	}
	core := NewCore()
	j, seq, err := openJournal(path, options, func(e journalEvent) error { _, err := applyEvent(core, e); return err })
	if err != nil {
		return nil, err
	}
	return startActor(mailbox, core, j, options, seq), nil
}
func startActor(mailbox int, core *Core, j *diskJournal, o JournalOptions, sequence uint64) *Actor {
	if mailbox < 1 {
		panic("positive frontier mailbox capacity required")
	}
	a := &Actor{in: make(chan command, mailbox), reads: make(chan command, mailbox), done: make(chan struct{})}
	go a.run(core, j, o, sequence)
	return a
}
func applyEvent(c *Core, e journalEvent) (answer, error) {
	r := answer{}
	kinds := 0
	if e.Offer != nil {
		kinds++
	}
	if len(e.Remove) > 0 {
		kinds++
	}
	if len(e.Consume) > 0 {
		kinds++
	}
	if e.Reward != nil {
		kinds++
	}
	if kinds != 1 {
		return r, errors.New("invalid frontier event shape")
	}
	if e.Offer != nil {
		added, err := c.Add(*e.Offer)
		if err != nil {
			return r, err
		}
		if added {
			r.added = 1
		}
	}
	for _, id := range e.Remove {
		if w, ok := c.Remove(id); ok {
			r.work = append(r.work, w)
		}
	}
	if e.Reward != nil {
		c.Reward(e.Reward.Site, e.Reward.Useful)
	}
	for _, id := range e.Consume {
		if work, ok := c.Remove(id); ok {
			c.Remember(work.Site, work.URL)
			r.work = append(r.work, work)
		}
	}
	return r, nil
}
func planEvent(c *Core, cmd command) (journalEvent, int, error) {
	e := journalEvent{}
	if len(cmd.consume) > 0 {
		for _, id := range cmd.consume {
			if entry := c.entries[id]; entry != nil {
				if observed, check := cmd.expected[id]; check && entry.work != observed {
					continue
				}
				e.Consume = append(e.Consume, id)
			}
		}
		return e, len(e.Consume), nil
	}
	if cmd.offer != nil {
		w := *cmd.offer
		if w.ID == 0 || w.URL == "" || w.Origin == "" || w.Site == "" || w.Depth < 0 || w.Hops < 0 {
			return e, 0, errors.New("invalid work")
		}
		if id, ok := c.urls[w.URL]; ok {
			old := c.entries[id].work
			if !(betterPath(w, old) || old.Repeated && !w.Repeated) {
				return e, 0, nil
			}
		} else {
			if _, exists := c.entries[w.ID]; exists {
				return e, 0, errors.New("work ID already owns another URL")
			}
			if o := c.origins[w.Origin]; o != nil && o.site != w.Site {
				return e, 0, errors.New("origin changed canonical site")
			}
		}
		e.Offer = &w
		return e, 1, nil
	}
	if len(cmd.remove) > 0 {
		for _, id := range cmd.remove {
			if c.entries[id] != nil {
				e.Remove = append(e.Remove, id)
			}
		}
		return e, len(e.Remove), nil
	}
	if cmd.reward != nil && cmd.reward.site != "" {
		e.Reward = &rewardEvent{cmd.reward.site, cmd.reward.useful}
		return e, 1, nil
	}
	return e, 0, nil
}
func (a *Actor) run(core *Core, j *diskJournal, o JournalOptions, sequence uint64) {
	defer close(a.done)
	var pending []frameCost
	used, bytes := 0, 0
	retire := func(through uint64) {
		n := 0
		for n < len(pending) && pending[n].sequence <= through {
			used -= pending[n].units
			bytes -= pending[n].bytes
			n++
		}
		pending = pending[n:]
		if len(pending) == 0 {
			pending = nil
		}
	}
	read := func(cmd command) {
		if err := cmd.ctx.Err(); err != nil {
			cmd.response <- answer{err: err}
			return
		}
		if cmd.find != nil {
			cmd.response <- answer{view: core.view(*cmd.find)}
			return
		}
		if cmd.stats {
			cmd.response <- answer{stats: core.stats()}
			return
		}
		q := cmd.window
		rows, err := core.Window(q.strategy, q.limit, q.credits, q.defaultCredit...)
		cmd.response <- answer{work: rows, err: err}
	}
	var synced <-chan uint64
	var failed <-chan struct{}
	if j != nil {
		synced = j.synced
		failed = j.done
	}
	for {
		var cmd command
		select {
		case cmd = <-a.reads:
			read(cmd)
			continue
		case through := <-synced:
			retire(through)
			continue
		case <-failed:
			a.failure = j.failure
			if a.failure == nil {
				a.failure = ErrClosed
			}
			return
		case cmd = <-a.in:
		}
		if err := cmd.ctx.Err(); err != nil {
			cmd.response <- answer{err: err}
			continue
		}
		if cmd.stop {
			if j != nil {
				close(j.stop)
				<-j.done
				a.failure = j.failure
			}
			cmd.response <- answer{err: a.failure}
			return
		}
		if cmd.auto && cmd.offer != nil {
			work, eligible := core.autoWork(*cmd.offer, cmd.force)
			if !eligible {
				cmd.response <- answer{}
				continue
			}
			if _, present := core.urls[work.URL]; !present && (cmd.limit < 0 || cmd.limit > 0 && core.Len() >= cmd.limit) {
				cmd.response <- answer{err: ErrColdStagingUnavailable}
				continue
			}
			cmd.offer = &work
		}
		event, units, err := planEvent(core, cmd)
		if err != nil || units == 0 {
			cmd.response <- answer{err: err}
			continue
		}
		if sequence == ^uint64(0) {
			cmd.response <- answer{err: errors.New("frontier journal sequence exhausted")}
			continue
		}
		event.Sequence = sequence + 1
		if j != nil {
			frame, err := encodeEvent(event)
			if err != nil {
				cmd.response <- answer{err: err}
				continue
			}
			if units > o.MaxVolatileWork || len(frame) > o.MaxVolatileBytes {
				cmd.response <- answer{err: errors.New("frontier event exceeds volatile budget")}
				continue
			}
			accepted := false
			for !accepted {
				var output chan journalWrite
				if used+units <= o.MaxVolatileWork && bytes+len(frame) <= o.MaxVolatileBytes {
					output = j.input
				}
				select {
				case output <- journalWrite{event.Sequence, frame}:
					accepted = true
				case q := <-a.reads:
					read(q)
				case through := <-synced:
					retire(through)
				case <-failed:
					a.failure = j.failure
					if a.failure == nil {
						a.failure = ErrClosed
					}
					cmd.response <- answer{err: a.failure}
					return
				case <-cmd.ctx.Done():
					cmd.response <- answer{err: cmd.ctx.Err()}
					accepted = true
					units = 0
				}
			}
			if units == 0 {
				continue
			}
			pending = append(pending, frameCost{event.Sequence, units, len(frame)})
			used += units
			bytes += len(frame)
		}
		sequence = event.Sequence
		result, err := applyEvent(core, event)
		result.err = err
		cmd.response <- result
		if err != nil {
			a.failure = err
			if j != nil {
				close(j.stop)
				<-j.done
			}
			return
		}
	}
}
func (a *Actor) closedError() error {
	if a.failure != nil {
		return a.failure
	}
	return ErrClosed
}
func (a *Actor) call(cmd command) answer {
	cmd.response = make(chan answer, 1)
	input := a.in
	if cmd.window != nil || cmd.find != nil || cmd.stats {
		input = a.reads
	}
	select {
	case <-cmd.ctx.Done():
		return answer{err: cmd.ctx.Err()}
	case <-a.done:
		return answer{err: a.closedError()}
	case input <- cmd:
	}
	if cmd.window == nil && cmd.find == nil && !cmd.stats {
		select {
		case result := <-cmd.response:
			return result
		case <-a.done:
			select {
			case result := <-cmd.response:
				return result
			default:
				return answer{err: a.closedError()}
			}
		}
	}
	select {
	case result := <-cmd.response:
		return result
	case <-cmd.ctx.Done():
		return answer{err: cmd.ctx.Err()}
	case <-a.done:
		select {
		case result := <-cmd.response:
			return result
		default:
			return answer{err: a.closedError()}
		}
	}
}
func (a *Actor) Offer(ctx context.Context, work []Work) (int, error) {
	n := 0
	for _, w := range work {
		r := a.call(command{ctx: ctx, offer: &w})
		n += r.added
		if r.err != nil {
			return n, r.err
		}
	}
	return n, nil
}
func (a *Actor) Window(ctx context.Context, strategy Strategy, limit int, credits map[string]int) ([]Work, error) {
	var snapshot map[string]int
	if credits != nil {
		snapshot = make(map[string]int, len(credits))
		for origin, n := range credits {
			snapshot[origin] = n
		}
	}
	r := a.call(command{ctx: ctx, window: &query{strategy: strategy, limit: limit, credits: snapshot}})
	return r.work, r.err
}
func (a *Actor) Remove(ctx context.Context, ids []uint64) ([]Work, error) {
	var rows []Work
	for start := 0; start < len(ids); start += 128 {
		part := append([]uint64(nil), ids[start:min(start+128, len(ids))]...)
		r := a.call(command{ctx: ctx, remove: part})
		rows = append(rows, r.work...)
		if r.err != nil {
			return rows, r.err
		}
	}
	return rows, nil
}
func (a *Actor) Reward(ctx context.Context, site string, useful bool) error {
	return a.call(command{ctx: ctx, reward: &reward{site, useful}}).err
}
func (a *Actor) Stop(ctx context.Context) error {
	err := a.call(command{ctx: ctx, stop: true}).err
	if errors.Is(err, ErrClosed) {
		return nil
	}
	return err
}

func (a *Actor) Find(ctx context.Context, url string) (*View, error) {
	r := a.call(command{ctx: ctx, find: &url})
	return r.view, r.err
}
func (a *Actor) Stats(ctx context.Context) (Stats, error) {
	r := a.call(command{ctx: ctx, stats: true})
	return r.stats, r.err
}
func (a *Actor) Plan(ctx context.Context, strategy Strategy, limit int, availability Availability) ([]Work, error) {
	overrides := make(map[string]int, len(availability.Overrides))
	for k, v := range availability.Overrides {
		overrides[k] = v
	}
	r := a.call(command{ctx: ctx, window: &query{strategy: strategy, limit: limit, credits: overrides, defaultCredit: []int{availability.DefaultCredit}}})
	return r.work, r.err
}

// NewActorFromCore is an explicit volatile diagnostic constructor, not a
// persistence or ownership migration API. The caller transfers exclusive Core ownership.
func NewActorFromCore(core *Core, mailbox int) *Actor {
	return startActor(mailbox, core, nil, JournalOptions{}, 0)
}
func (a *Actor) Discover(ctx context.Context, work []Work) (int, error) {
	n := 0
	for _, w := range work {
		r := a.call(command{ctx: ctx, offer: &w, auto: true})
		n += r.added
		if r.err != nil {
			return n, r.err
		}
	}
	return n, nil
}

func (a *Actor) Consume(ctx context.Context, ids []uint64) ([]Work, error) {
	var rows []Work
	for start := 0; start < len(ids); start += 128 {
		part := append([]uint64(nil), ids[start:min(start+128, len(ids))]...)
		r := a.call(command{ctx: ctx, consume: part})
		rows = append(rows, r.work...)
		if r.err != nil {
			return rows, r.err
		}
	}
	return rows, nil
}

// ConsumeObserved forgets only the pending version actually accepted by the
// queue. A better discovery arriving during publication stays pending. This is
// a comparison against the copied work, not another lease or receipt protocol.
func (a *Actor) ConsumeObserved(ctx context.Context, work []Work) ([]Work, error) {
	var consumed []Work
	for start := 0; start < len(work); start += 128 {
		ids := make([]uint64, 0, min(128, len(work)-start))
		expected := map[uint64]Work{}
		for _, w := range work[start:min(start+128, len(work))] {
			ids = append(ids, w.ID)
			expected[w.ID] = w
		}
		r := a.call(command{ctx: ctx, consume: ids, expected: expected})
		consumed = append(consumed, r.work...)
		if r.err != nil {
			return consumed, r.err
		}
	}
	return consumed, nil
}

var ErrColdStagingUnavailable = errors.New("RAM diagnostic pending budget reached; cold staging is not implemented")

func (a *Actor) DiscoverBounded(ctx context.Context, work []Work, limit int, explicit bool) (int, error) {
	n := 0
	for _, w := range work {
		r := a.call(command{ctx: ctx, offer: &w, auto: true, force: explicit, limit: limit})
		n += r.added
		if r.err != nil {
			return n, r.err
		}
	}
	return n, nil
}
