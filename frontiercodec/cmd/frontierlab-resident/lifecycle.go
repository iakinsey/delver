package main

// This offline screen exercises full captured request materialization and the
// retained durable queue contract. It never fetches a destination. Counts below
// are synthetic lifecycle completions, not successful pages or network RPS.
import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/iakinsey/delver/flow"
	lab "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

type lifecycleSamples struct {
	sync.Mutex
	stages    map[string][]float64
	completed int64
}

func (s *lifecycleSamples) add(name string, start time.Time) {
	s.Lock()
	defer s.Unlock()
	if len(s.stages[name]) < 100000 {
		s.stages[name] = append(s.stages[name], float64(time.Since(start))/float64(time.Millisecond))
	}
}
func (s *lifecycleSamples) summary() map[string]interface{} {
	s.Lock()
	defer s.Unlock()
	result := map[string]interface{}{}
	for name, values := range s.stages {
		v := append([]float64(nil), values...)
		sort.Float64s(v)
		if len(v) > 0 {
			result[name] = map[string]interface{}{"samples": len(v), "p50_ms": v[len(v)/2], "p95_ms": v[len(v)*95/100], "p99_ms": v[len(v)*99/100], "max_ms": v[len(v)-1]}
		}
	}
	return result
}

type lifecycleOptions struct {
	Requests       bool
	ResidentBudget int64
}

func lifecycleScreen(input, output, cold string, seconds int, appendJournal bool, expectedPolicy string, options ...lifecycleOptions) (err error) {
	settings := lifecycleOptions{ResidentBudget: 32 << 20}
	if len(options) > 1 {
		return errors.New("one lifecycle settings value required")
	}
	if len(options) == 1 {
		settings = options[0]
	}
	if settings.ResidentBudget < 1<<20 || settings.ResidentBudget > 512<<20 {
		return errors.New("resident working budget must be1–512MiB")
	}
	if seconds < 5 || seconds > 600 || cold == "" {
		return errors.New("isolated cold working copy and5–600seconds required")
	}
	// Refuse the verified baseline; experiments receive an explicitly disposable
	// working copy. The caller must hold the external measurement lock.
	if filepath.Base(cold) != "working" {
		return errors.New("cold root must be an isolated directory named working")
	}
	if err = os.Mkdir(output, 0700); err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(cold, "complete.json"))
	if err != nil {
		return err
	}
	var complete struct {
		Complete bool  `json:"complete"`
		Records  int64 `json:"records"`
	}
	if err = json.Unmarshal(raw, &complete); err != nil || !complete.Complete {
		return errors.New("closed complete fixture required")
	}
	p, err := protection.Open(filepath.Join(cold, "policy.sqlite"))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, p.Close()) }()
	if expectedPolicy == "" || p.RecoveryPolicy().Digest != expectedPolicy {
		return errors.New("cold fixture protection revision differs from required experiment policy")
	}
	raw, err = os.ReadFile(filepath.Join(cold, "cold", "manifest.json"))
	if err != nil {
		return err
	}
	var manifest lab.Manifest
	if err = json.Unmarshal(raw, &manifest); err != nil {
		return err
	}
	if err = manifest.Validate(); err != nil {
		return err
	}
	f, err := os.Open(input)
	if err != nil {
		return err
	}
	defer f.Close()
	hash := sha256.New()
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 64<<10), 2<<20)
	groups := make([][]lab.ResidentChange, len(manifest.Owners))
	var count int64
	// Preserve exact projection bytes for the actor's immutable baseline binding.
	for scan.Scan() {
		hash.Write(scan.Bytes())
		hash.Write([]byte{'\n'})
		var row lab.ResidentChange
		if err = json.Unmarshal(scan.Bytes(), &row); err != nil {
			return err
		}
		if len(row.Row.Payload) > 0 && !bytes.Equal(bytes.TrimSpace(row.Row.Payload), []byte("null")) {
			return errors.New("active projection has opaque data")
		}
		row.Row.Payload = nil
		if err = p.Check(row.Row.URI); err != nil {
			return err
		}
		owner, e := manifest.RouteCanonicalSite(row.Row.Site)
		if e != nil {
			return e
		}
		groups[owner.Shard] = append(groups[owner.Shard], row)
		count++
	}
	if err = scan.Err(); err != nil {
		return err
	}
	source := hex.EncodeToString(hash.Sum(nil))
	pool := lab.NewResidentMemory(settings.ResidentBudget)
	var engines []lab.Engine
	var projections []*lab.AppendProjection
	var coldBases []*lab.Pebble
	var actors []*lab.ResidentShard
	defer func() {
		for _, actor := range actors {
			actor.Close()
		}
		for _, engine := range engines {
			err = errors.Join(err, engine.Close())
		}
		for _, base := range coldBases {
			err = errors.Join(err, base.Close())
		}
	}()
	bootstrap := time.Now()
	databaseBudget := int64(32 << 20)
	if appendJournal {
		databaseBudget = 24 << 20
	}
	for i, owner := range manifest.Owners {
		e, eerr := lab.OpenPebble(filepath.Join(cold, "cold", owner.Directory), databaseBudget/int64(len(groups)))
		if eerr != nil {
			return eerr
		}
		var engine lab.Engine = e
		if appendJournal {
			journal, jerr := lab.OpenAppendProjection(context.Background(), e, filepath.Join(output, fmt.Sprintf("owner-%02d.wal", i)), 2<<20)
			if jerr != nil {
				e.Close()
				return jerr
			}
			engine = journal
			projections = append(projections, journal)
			coldBases = append(coldBases, e)
		}
		engines = append(engines, engine)
		open := lab.OpenResidentShard
		if settings.Requests {
			provider, ok := engine.(lab.Snapshotter)
			if !ok {
				return errors.New("bootstrap requires committed cold request view")
			}
			view, err := provider.ReadView(context.Background())
			if err != nil {
				return err
			}
			for pos := range groups[i] {
				current, err := lab.LoadResidentCurrent(context.Background(), view, groups[i][pos].Row.ID, p)
				if err != nil {
					view.Close()
					return err
				}
				row, err := lab.CandidatePending(current.Record)
				if err != nil {
					view.Close()
					return err
				}
				if current.Record.Candidate.State != "pending" || row.URI != groups[i][pos].Row.URI || row.Site != groups[i][pos].Row.Site || row.Origin != groups[i][pos].Row.Origin || row.Generation != groups[i][pos].Row.Generation || row.Class != groups[i][pos].Row.Class {
					view.Close()
					return errors.New("full active request differs from verified projection")
				}
				groups[i][pos].Candidate = &current.Record.Candidate
				version := current.Revision
				groups[i][pos].ExpectedRevision = &version
			}
			if err = view.Close(); err != nil {
				return err
			}
			open = lab.OpenResidentRequestOwner
		}
		actor, eerr := open(context.Background(), engine, source, groups[i], settings.ResidentBudget, p, pool)
		if eerr != nil {
			return eerr
		}
		actors = append(actors, actor)
	}
	groups = nil
	bootstrapMS := float64(time.Since(bootstrap)) / float64(time.Millisecond)
	params := flow.Default()
	params.Mode = "fixed"
	params.Concurrency = 24
	params.Maximum = 24
	controller, eerr := flow.New(flow.WithBroker(context.Background(), flow.NewBroker(flow.ExecutionLimits{Concurrency: 64, HostConcurrency: 2, HostDelay: flow.Duration(100 * time.Millisecond)})), "resident-offline", params, nil)
	if eerr != nil {
		return eerr
	}
	defer controller.Close()
	q, err := queue.NewCrawlQueue(queue.CrawlQueueParams{Path: filepath.Join(output, "requests"), CrawlID: "resident-offline", MaxAttempts: 3, CacheBudgetMB: 16, AcceptFrontierGenerations: true, NotifyDispatch: true})
	if err != nil {
		return err
	}
	q.(interface{ SetProtection(*protection.Policy) }).SetProtection(p)
	q.(interface {
		SetOriginAdmission(*flow.Controller, int, int, int)
	}).SetOriginAdmission(controller, 2, 4096, 4096)
	q.(interface {
		SetDispatchGate(func(context.Context) (func(), error))
	}).SetDispatchGate(controller.Acquire)
	defer func() {
		err = errors.Join(err, q.Stop())
		if closer, ok := q.(interface{ Close() error }); ok {
			err = errors.Join(err, closer.Close())
		}
	}()
	if err = q.Prepare(); err != nil {
		return err
	}
	if err = q.Start(); err != nil {
		return err
	}
	// The durable queue delivers to one consumer. Other owner goroutines can
	// publish while a slow shard commits; no frontier-wide writer coordinates them.
	samples := &lifecycleSamples{stages: map[string][]float64{}}
	start := time.Now()
	deadline := start.Add(time.Duration(seconds) * time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type delivery struct {
		done      chan error
		published chan struct{}
		current   lab.ResidentCurrent
		owner     int
		id        string
		enqueued  time.Time
		started   time.Time
	}
	var deliveries sync.Map
	consumerDone := make(chan error, 24)
	for consumer := 0; consumer < 24; consumer++ {
		go func() {
			for {
				select {
				case <-ctx.Done():
					consumerDone <- nil
					return
				case msg := <-q.GetChannel():
					v, ok := deliveries.Load(msg.ID)
					if !ok {
						consumerDone <- errors.New("queue delivered unknown identity")
						cancel()
						return
					}
					d := v.(*delivery)
					samples.add("queue_publication_to_delivery", d.enqueued)
					publishedWait := time.Now()
					select {
					case <-d.published:
					case <-ctx.Done():
						consumerDone <- ctx.Err()
						return
					}
					samples.add("delivery_wait_for_publication_ack", publishedWait)
					t := time.Now()
					c := d.current.Record
					c.Candidate.State = "done"
					c.Candidate.Terminal = time.Now().UnixNano()
					row, e := lab.CandidatePending(c)
					if e == nil {
						version := d.current.Revision
						e = actors[d.owner].Apply(ctx, d.id+"/complete", []lab.ResidentChange{{Row: row, State: "terminal", ExpectedRevision: &version}})
					}
					samples.add("completion_frontier_sync", t)
					if e == nil {
						t = time.Now()
						e = q.EndTransaction(msg, true)
						samples.add("queue_completion_sync", t)
					}
					if e == nil {
						samples.add("complete_durable_lifecycle", d.started)
						samples.Lock()
						samples.completed++
						samples.Unlock()
					}
					d.done <- e
					deliveries.Delete(msg.ID)
					if e != nil {
						consumerDone <- e
						cancel()
						return
					}
				}
			}
		}()
	}
	var wg sync.WaitGroup
	fail := make(chan error, len(actors))
	for shard, actor := range actors {
		wg.Add(1)
		go func(shard int, actor *lab.ResidentShard) {
			defer wg.Done()
			var serial int64
			stop := func(e error) { fail <- e; cancel() }
			for time.Now().Before(deadline) && ctx.Err() == nil {
				whole := time.Now()
				serial++
				t := time.Now()
				heads, e := actor.Select(ctx, "b", 0, 16, uint64(serial), func(origin string) bool {
					capacity, err := q.(interface{ PublicationOriginCapacity(string) (int, error) }).PublicationOriginCapacity(origin)
					return err == nil && capacity > 0
				})
				samples.add("selection_owner_handoff", t)
				if e != nil {
					stop(e)
					return
				}
				if len(heads) == 0 {
					return
				}
				var currents []lab.ResidentCurrent
				var changes []lab.ResidentChange
				var release []func()
				releaseAll := func() {
					for _, fn := range release {
						fn()
					}
					release = nil
				}
				for _, head := range heads {
					t = time.Now()
					var current lab.ResidentCurrent
					var err error
					if settings.Requests {
						current, err = actor.Current(ctx, head.ID)
					} else {
						current, err = lab.ReadResidentCurrent(ctx, engines[shard], head.ID, p)
					}
					samples.add("request_materialization_and_policy", t)
					if err != nil {
						releaseAll()
						stop(err)
						return
					}
					if current.Record.Candidate.State != "pending" {
						releaseAll()
						stop(errors.New("selected nonpending request"))
						return
					}
					undo, ready, err := q.(interface {
						TryPublication(message.FetcherRequest) (func(), bool, error)
					}).TryPublication(current.Record.Candidate.Request)
					if err != nil {
						releaseAll()
						stop(err)
						return
					}
					if !ready {
						continue
					}
					release = append(release, undo)
					current.Record.Candidate.State = "reserved"
					row, err := lab.CandidatePending(current.Record)
					if err != nil {
						releaseAll()
						stop(err)
						return
					}
					version := current.Revision
					changes = append(changes, lab.ResidentChange{Row: row, State: "reserved", ExpectedRevision: &version})
					currents = append(currents, current)
				}
				samples.add("selection_and_full_request_preparation", whole)
				if len(changes) == 0 {
					releaseAll()
					continue
				}
				operation := fmt.Sprintf("screen/%d/%d", shard, serial)
				t = time.Now()
				reserved, err := actor.ApplyRevision(ctx, operation+"/reserve", changes)
				samples.add("reservation_sync_batch", t)
				if err != nil {
					releaseAll()
					stop(err)
					return
				}
				var messages []types.Message
				var batch []*delivery
				for _, current := range currents {
					msg, err := types.NewMessage(current.Record.Candidate.Request, types.FetcherRequestType)
					if err != nil {
						releaseAll()
						stop(err)
						return
					}
					d := &delivery{done: make(chan error, 1), published: make(chan struct{}), owner: shard, id: fmt.Sprintf("%s/%d", operation, current.Record.ID), enqueued: time.Now(), started: whole}
					deliveries.Store(msg.ID, d)
					batch = append(batch, d)
					messages = append(messages, msg)
				}
				t = time.Now()
				results, err := q.(interface {
					PutBatchContext(context.Context, []types.Message, int) ([]queue.EnqueueResult, error)
				}).PutBatchContext(ctx, messages, 0)
				samples.add("queue_publication_sync_batch", t)
				releaseAll()
				if err != nil {
					stop(err)
					return
				}
				if len(results) != len(messages) {
					stop(errors.New("queue returned incomplete durable batch"))
					return
				}
				for _, result := range results {
					if !result.Committed || result.Suppressed {
						stop(errors.New("queue did not commit eligible captured request"))
						return
					}
				}
				changes = nil
				for i, current := range currents {
					current.Record.Candidate.State = "dispatched"
					row, err := lab.CandidatePending(current.Record)
					if err != nil {
						stop(err)
						return
					}
					version := reserved
					changes = append(changes, lab.ResidentChange{Row: row, State: "dispatched", ExpectedRevision: &version})
					currents[i] = current
				}
				t = time.Now()
				acknowledged, err := actor.ApplyRevision(ctx, operation+"/ack", changes)
				samples.add("publication_ack_sync_batch", t)
				if err != nil {
					stop(err)
					return
				}
				for i, d := range batch {
					d.current = lab.ResidentCurrent{Record: currents[i].Record, Revision: acknowledged}
					close(d.published)
				}
				for _, d := range batch {
					select {
					case err = <-d.done:
						if err != nil {
							stop(err)
							return
						}
					case <-ctx.Done():
						return
					}
				}
			}
		}(shard, actor)
	}
	wg.Wait()
	cancel()
	var consumerErr error
	for consumer := 0; consumer < 24; consumer++ {
		e := <-consumerDone
		if e != nil && !errors.Is(e, context.Canceled) {
			consumerErr = e
		}
	}
	select {
	case e := <-fail:
		return e
	default:
	}
	if consumerErr != nil && !errors.Is(consumerErr, context.Canceled) {
		return consumerErr
	}
	if q.Len() != 0 {
		return errors.New("durable queue did not drain")
	}
	measurementEnd := time.Now()
	projectionMetrics := []map[string]int64{}
	for _, projection := range projections {
		projectionMetrics = append(projectionMetrics, projection.Metrics())
	}
	projectionDebt := []map[string]interface{}{}
	for _, projection := range projections {
		debt, frames, age := projection.Debt()
		projectionDebt = append(projectionDebt, map[string]interface{}{"bytes": debt, "frames": frames, "oldest_ms": float64(age) / float64(time.Millisecond)})
	}
	drainStart := time.Now()
	shards := len(actors)
	residentBytes := pool.Used()
	for _, actor := range actors {
		actor.Close()
	}
	actors = nil
	for _, engine := range engines {
		if closeErr := engine.Close(); closeErr != nil {
			return closeErr
		}
	}
	engines = nil
	for _, base := range coldBases {
		if closeErr := base.Close(); closeErr != nil {
			return closeErr
		}
	}
	coldBases = nil
	finalDebt := []map[string]interface{}{}
	for _, projection := range projections {
		debt, frames, age := projection.Debt()
		finalDebt = append(finalDebt, map[string]interface{}{"bytes": debt, "frames": frames, "oldest_ms": float64(age) / float64(time.Millisecond)})
		if debt != 0 || frames != 0 {
			return errors.New("cold projection did not fully drain")
		}
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"request_owner": settings.Requests, "resident_budget_bytes": settings.ResidentBudget, "resident_peak_accounted_bytes": pool.Peak(), "resident_accounted_at_measurement_end": residentBytes, "shutdown_and_projection_drain_ms": float64(time.Since(drainStart)) / float64(time.Millisecond), "final_projection_debt": finalDebt, "database_cache_budget_bytes": databaseBudget, "append_buffer_budget_bytes": len(projections) * (2 << 20), "policy_digest": expectedPolicy, "projection_metrics": projectionMetrics, "append_journal": appendJournal, "projection_debt_at_measurement_end": projectionDebt, "scope": "offline synthetic lifecycle on captured requests; no fetching, extraction, family observations, report writes or RPS acceptance", "fixture_records": complete.Records, "initial_active": count, "shards": shards, "projection_sha256": source, "completed_synthetic_deliveries": samples.completed, "elapsed_seconds": measurementEnd.Sub(start).Seconds(), "bootstrap_ms": bootstrapMS, "stages": samples.summary(), "remaining_queue": q.Len(), "resident_accounted_bytes": pool.Used()})
}
