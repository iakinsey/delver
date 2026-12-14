package application

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/gateway"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/resource/objectstore"
	"github.com/iakinsey/delver/types"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func (w *Workspace) protectionLoop() {
	defer w.background.Done()
	nextRefresh := time.Now()
	feedDone := make(chan struct{}, 1)
	refreshing := false
	timer := time.NewTicker(time.Second)
	defer timer.Stop()
	for {
		select {
		case <-w.ctx.Done():
			return
		case <-timer.C:
		case <-feedDone:
			refreshing = false
		}
		if w.protection.HealthError() != nil {
			if e := w.protection.Flush(); e != nil {
				continue
			}
		}

		if !refreshing && time.Now().After(nextRefresh) {
			nextRefresh = time.Now().Add(time.Minute)
			if due := w.protection.DueFeeds(time.Now()); len(due) > 0 {
				refreshing = true
				list := due[0]
				w.background.Add(1)
				go func() {
					defer w.background.Done()
					defer func() { feedDone <- struct{}{} }()
					w.refreshProtectionFeed(list)
				}()
			}
		}
		pending := w.protection.Pending()
		if len(pending) == 0 {
			continue
		}
		batch := []protection.Incident{pending[0]}
		if pending[0].Kind == "restricted" {
			for _, incident := range pending[1:] {
				if incident.Kind == "restricted" {
					batch = append(batch, incident)
				}
			}
		}
		ctx, finish, ok := w.startProtectionCleanup()
		if !ok {
			continue
		}
		if e := w.purgeIncidents(ctx, batch); e != nil {
			if ctx.Err() != nil {
				e = ctx.Err()
			}
			w.recordProtectionCleanupError(batch, e)
		}
		finish()
	}
}
func (w *Workspace) captureProtectionTargets(ctx context.Context, i protection.Incident) (protection.Incident, error) {
	if i.Progress == nil {
		i.Progress = map[string]string{}
	}
	if i.Progress["targets"] != "captured" {
		w.mu.Lock()
		r := w.records[i.CrawlID]
		var selected *CrawlRun
		if r != nil {
			for _, run := range r.Runs {
				if run.ID == i.RunID {
					copy := run
					selected = &copy
				}
			}
		}
		w.mu.Unlock()
		if selected == nil {
			return i, fmt.Errorf("detecting run unavailable")
		}
		a, e := prepareRunPipeline(w.runRoot(i.CrawlID, i.RunID), *selected)
		if e != nil {
			return i, e
		}
		path := a.Config.API.OperationsPath + ".report.sqlite"
		_, statErr := os.Stat(path)
		s, e := report.Open(path, os.IsNotExist(statErr))
		if e != nil {
			return i, e
		}
		targets, revision, partial, e := s.IncomingSites(ctx, i.URL, i.Depth)
		s.Close()
		if e != nil {
			return i, e
		}
		i.Targets = nil
		for _, v := range targets {
			reason := "detected_site"
			if v.Distance > 0 {
				reason = "incoming_link_depth"
			}
			i.Targets = append(i.Targets, protection.Target{Site: v.Site, Distance: v.Distance, Reason: reason})
		}
		i.Revision = revision
		i.Partial = partial
		i.Progress["targets"] = "captured"
		if e = w.protection.SetIncident(i); e != nil {
			return i, e
		}
	}
	return i, nil
}

func (w *Workspace) executeProtectionPurge(ctx context.Context, i protection.Incident, persist func(protection.Incident) error) (result error) {
	i.State = "running"
	i.Error = ""
	if i.Cleanup == nil {
		i.Cleanup = &protection.CleanupProgress{Started: time.Now().UTC()}
	} else {
		v := *i.Cleanup
		i.Cleanup = &v
	}
	lastProgress := time.Time{}
	var progressError error
	progressCtx, cancelProgress := context.WithCancel(ctx)
	ctx = progressCtx
	defer cancelProgress()
	defer func() {
		if progressError != nil {
			result = progressError
		}
	}()
	setPhase := func(phase, destination string) error {
		if i.Progress == nil {
			i.Progress = map[string]string{}
		}
		if !i.Cleanup.PhaseStarted.IsZero() {
			i.Progress["timing/"+i.Cleanup.Destination+"/"+i.Cleanup.Phase] = fmt.Sprintf("%.3fs; %d records", time.Since(i.Cleanup.PhaseStarted).Seconds(), i.Cleanup.Processed)
		}
		i.Cleanup.PhaseStarted = time.Now().UTC()
		i.Cleanup.Phase = phase
		i.Cleanup.Destination = destination
		i.Cleanup.Processed = 0
		i.Cleanup.Updated = time.Now().UTC()
		lastProgress = time.Now()
		return persist(i)
	}
	ctx = protection.WithCleanupReporter(ctx, func(n int64) {
		i.Cleanup.Processed += n
		if time.Since(lastProgress) >= time.Second {
			i.Cleanup.Updated = time.Now().UTC()
			if e := persist(i); e != nil {
				progressError = e
				cancelProgress()
			}
			lastProgress = time.Now()
		}
	})
	if e := setPhase("fencing", ""); e != nil {
		return e
	}

	w.cancelProtectionAnalyses()
	fenceCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	e := w.protection.WaitWrites(fenceCtx)
	if e == nil {
		e = w.waitReportReaders(fenceCtx)
	}
	cancel()
	if e != nil {
		return fmt.Errorf("purge write fence: %w", e)
	}
	matcher := protection.NewMatcher(i.Entries, i.Targets)
	match := matcher.Matches
	flightCtx, finishFlights := context.WithTimeout(ctx, 30*time.Second)
	err := w.protection.WaitMatching(flightCtx, match)
	finishFlights()
	if err != nil {
		return fmt.Errorf("affected deliveries: %w", err)
	}

	w.mu.Lock()
	ids := []string{}
	for id := range w.records {
		ids = append(ids, id)
	}
	w.mu.Unlock()
	for _, id := range ids {
		if e := ctx.Err(); e != nil {
			return e
		}
		w.mu.Lock()
		slot := w.slots[id]
		w.mu.Unlock()
		if slot == nil {
			continue
		}
		slot.mu.Lock()
		w.mu.Lock()
		r := w.records[id]
		if r == nil {
			w.mu.Unlock()
			slot.mu.Unlock()
			continue
		}
		runs := append([]CrawlRun(nil), r.Runs...)
		w.mu.Unlock()
		supervisor := slot.supervisor
		slot.mu.Unlock()
		e := func() error {
			var live *preparedApplication
			s := supervisor
			if s != nil {
				s.log.purge(match)
				s.mu.Lock()
				if protection.References(s.lastError, match) {
					s.lastError = ""
				}
				s.mu.Unlock()
			}

			var control *runtimeControl
			if s != nil {
				s.mu.Lock()
				control = s.control
				s.mu.Unlock()
			}
			if control != nil {
				control.storageMu.RLock()
				defer control.storageMu.RUnlock()
				control.mu.Lock()
				live = control.prepared
				control.mu.Unlock()

			}

			for _, run := range runs {
				key := id + "/" + run.ID
				if i.Progress[key] == "complete" {
					continue
				}
				e := func() (result error) {
					if e := w.purgeNativeArchives(ctx, r, run, match, setPhase); e != nil {
						return e
					}
					a, e := prepareRunPipeline(w.runRoot(id, run.ID), run)
					if e != nil {
						return e
					}
					a.Config.HTTPClient.Protection = w.protection
					e = Validate(a)
					if e != nil {
						return e
					}
					var resources map[string]interface{}
					if live != nil && s.runID == run.ID {
						resources = live.resources
						if e = setPhase("purging", key+"/results"); e != nil {
							return e
						}
						for _, m := range live.workers {
							if p, ok := m.(interface {
								PurgeMatching(context.Context, func(string) bool) error
							}); ok {
								if e := p.PurgeMatching(ctx, match); e != nil {
									return e
								}
							}
						}
					} else {
						resources = map[string]interface{}{}
						closers := []func() error{}
						defer func() {
							for _, close := range closers {
								result = errors.Join(result, close())
							}
						}()
						for _, res := range a.Resources {
							switch res.Type {
							case "frontier_store":
								var p frontier.StoreParams
								if e = json.Unmarshal(res.Parameters, &p); e != nil {
									return e
								}
								if _, e = os.Stat(p.Path); os.IsNotExist(e) {
									continue
								}
								store, e := frontier.OpenStore(p)
								if e != nil {
									return e
								}
								resources[res.Name] = store
								closers = append(closers, func() error { return store.Close() })
							case "crawl_queue":
								var p queue.CrawlQueueParams
								if e = json.Unmarshal(res.Parameters, &p); e != nil {
									return e
								}
								if _, e = os.Stat(p.Path); os.IsNotExist(e) {
									continue
								}
								q, e := queue.NewCrawlQueue(p)
								if e != nil {
									return e
								}
								resources[res.Name] = q
								closers = append(closers, func() error {
									if c, ok := q.(io.Closer); ok {
										return c.Close()
									}
									return nil
								})
							case "file_queue":
								var p queue.FileQueueParams
								if e = json.Unmarshal(res.Parameters, &p); e != nil {
									return e
								}
								if _, e = os.Stat(p.Path); os.IsNotExist(e) {
									continue
								}
								q := queue.NewFileQueue(p)
								resources[res.Name] = q
								closers = append(closers, func() error { return q.Stop() })
							case "filesystem_object_store":
								var p objectstore.FilesystemObjectStoreParams
								if e = json.Unmarshal(res.Parameters, &p); e != nil {
									return e
								}
								if _, e = os.Stat(p.Path); e == nil {
									resources[res.Name] = objectstore.NewFilesystemObjectStore(p)
								}
							default:
								registryMutex.RLock()
								factory := resourceFactories[res.Type]
								aware := resourceProtection[res.Type] == ProtectionAware
								registryMutex.RUnlock()
								if aware {
									value, e := factory(ctx, res.Parameters, (&preparedApplication{ctx: ctx, app: a}).dependencies())
									if e != nil {
										return e
									}
									resources[res.Name] = value
									if close, ok := value.(io.Closer); ok {
										closers = append(closers, func() error { return close.Close() })
									}
									if e = checkProtectionParticipant(value, w.protection, "resource", res.Type); e != nil {
										return e
									}
									value.(ProtectionParticipant).SetProtection(w.protection)
								}
							}
						}
					}

					ctx := protection.WithCleanupObjects(ctx, func(keys []string) error {
						for _, key := range keys {
							for _, res := range resources {
								if store, ok := res.(objectstore.ObjectStore); ok {
									if e := ctx.Err(); e != nil {
										return e
									}
									if e := store.Delete(types.UUID(key)); e != nil && !os.IsNotExist(e) {
										return e
									}
								}
							}
						}
						return nil
					})
					customWorkers := []ProtectionParticipant{}
					if live == nil || s.runID != run.ID {
						for _, wc := range a.Workers {
							registryMutex.RLock()
							factory := workerFactories[wc.Type]
							aware := workerProtection[wc.Type] == ProtectionAware
							registryMutex.RUnlock()
							if !aware {
								continue
							}
							value, e := factory(ctx, wc.Parameters, resources, (&preparedApplication{ctx: ctx, app: a}).dependencies())
							if e != nil {
								return e
							}
							defer value.OnComplete()
							if e = checkProtectionParticipant(value, w.protection, "worker", wc.Type); e != nil {
								return e
							}
							participant := value.(ProtectionParticipant)
							participant.SetProtection(w.protection)
							if e = participant.PurgeMatching(ctx, match); e != nil {
								return e
							}
							customWorkers = append(customWorkers, participant)
						}
					}
					for name, res := range resources {
						if e = setPhase("purging", key+"/resource/"+name); e != nil {
							return e
						}
						i.Progress[key+"/resource/"+name] = "purging"
						if e = persist(i); e != nil {
							return e
						}
						if p, ok := res.(interface {
							PurgeProtection(context.Context, []protection.Entry, []protection.Target) error
						}); ok {
							if e = p.PurgeProtection(ctx, i.Entries, i.Targets); e != nil {
								return e
							}
						} else if p, ok := res.(interface {
							PurgeMatching(context.Context, func(string) bool) error
						}); ok {
							if e = p.PurgeMatching(ctx, match); e != nil {
								return e
							}
						}
					}
					if live == nil {
						retained := map[types.UUID]bool{}
						for _, res := range resources {
							if q, ok := res.(interface{ ReferencedObjects() ([]types.UUID, error) }); ok {
								refs, e := q.ReferencedObjects()
								if e != nil {
									return e
								}
								for _, ref := range refs {
									retained[ref] = true
								}
							}
						}
						for _, res := range resources {
							if o, ok := res.(interface {
								Reconcile(map[types.UUID]bool) error
							}); ok {
								if e = o.Reconcile(retained); e != nil {
									return e
								}
							}
						}
					}

					for _, wc := range a.Workers {
						if wc.Type == "jsonl_sink" && (live == nil || s.runID != run.ID) {
							var p struct {
								Path string `json:"path"`
							}
							if e = json.Unmarshal(wc.Parameters, &p); e != nil {
								return e
							}
							if e = protection.RewriteJSONL(ctx, p.Path, match); e != nil {
								return e
							}
						}
					}
					for _, wc := range a.Workers {
						if wc.Type == "transformer" {
							var p struct {
								Addresses []string `json:"search_addresses"`
							}
							if e = json.Unmarshal(wc.Parameters, &p); e != nil {
								return e
							}
							if len(p.Addresses) > 0 {
								if !run.LogsScoped {
									return fmt.Errorf("legacy Elasticsearch documents require ownership migration before protection cleanup")
								}
								if e = gateway.PurgeMatchingLogs(ctx, p.Addresses, id, run.ID, match); e != nil {
									return e
								}
								i.Progress[key+"/elasticsearch/"+wc.Name] = "verified"
								if e = persist(i); e != nil {
									return e
								}
							}
						}
					}
					if e = setPhase("purging", key+"/report"); e != nil {
						return e
					}
					reportPath := a.Config.API.OperationsPath + ".report.sqlite"
					if e = w.cleanupProtectionAtlases(ctx, reportPath); e != nil {
						return e
					}
					if live == nil {
						report.Forget(reportPath)
					}
					if _, e = os.Stat(reportPath); e == nil {
						var store *report.Store
						owned := false
						if live != nil && s.runID == run.ID && live.reporting != nil {
							store = live.reporting
						} else {
							store, e = report.Open(reportPath, false)
							owned = true
						}
						if e != nil {
							return e
						}
						closeReport := func() error {
							if owned {
								return store.Close()
							}
							return nil
						}

						if e = store.PurgeMatchingHosts(ctx, matcher.MatchesDomain); e != nil {
							closeReport()
							return e
						}
						for _, entry := range i.Entries {
							if !entry.Domain {
								if e = store.PurgeURL(ctx, entry.Value); e != nil {
									closeReport()
									return e
								}
							}
						}
						if e = setPhase("verifying", key+"/report"); e != nil {
							return e
						}
						if e = store.VerifyPurged(ctx, i.Entries, i.Targets); e != nil {
							closeReport()
							return e
						}
						i.Progress[key+"/report"] = "verified"
						if e = persist(i); e != nil {
							closeReport()
							return e
						}
						if e = closeReport(); e != nil {
							return e
						}
					} else if !os.IsNotExist(e) {
						return e
					}
					if e = w.cleanupProtectionAtlases(ctx, reportPath); e != nil {
						return e
					}
					if live != nil && s.runID == run.ID {
						s.mu.Lock()
						live.configMu.Lock()
						e = purgeApplicationSources(&live.app, match)
						if e == nil {
							e = purgeApplicationSources(&s.state.Active, match)
						}
						live.configMu.Unlock()
						s.mu.Unlock()
						if e != nil {
							return e
						}
					}

					if live != nil && s.runID == run.ID {
						for _, manager := range live.workers {
							if v, ok := manager.(interface {
								VerifyNoMatches(context.Context, func(string) bool) error
							}); ok {
								if e = v.VerifyNoMatches(ctx, match); e != nil {
									return e
								}
							}
						}
					}
					for _, participant := range customWorkers {
						if e = participant.VerifyNoMatches(ctx, match); e != nil {
							return e
						}
					}
					// Verification is separate from mutation; an incomplete cleanup must never
					// acquire a completed checkpoint.
					for name, res := range resources {
						if e = setPhase("verifying", key+"/resource/"+name); e != nil {
							return e
						}
						if v, ok := res.(interface {
							VerifyProtection(context.Context, []protection.Entry, []protection.Target) error
						}); ok {
							if e = v.VerifyProtection(ctx, i.Entries, i.Targets); e != nil {
								return e
							}
						} else if v, ok := res.(interface {
							VerifyNoMatches(context.Context, func(string) bool) error
						}); ok {
							if e = v.VerifyNoMatches(ctx, match); e != nil {
								return e
							}
						}
						i.Progress[key+"/resource/"+name] = "verified"
						if e = persist(i); e != nil {
							return e
						}
					}
					for _, wc := range a.Workers {
						if wc.Type == "jsonl_sink" {
							var p struct {
								Path string `json:"path"`
							}
							if e = json.Unmarshal(wc.Parameters, &p); e != nil {
								return e
							}
							if e = setPhase("verifying", key+"/results/"+wc.Name); e != nil {
								return e
							}
							if e = protection.VerifyJSONL(ctx, p.Path, match); e != nil {
								return e
							}
							i.Progress[key+"/results/"+wc.Name] = "verified"
							if e = persist(i); e != nil {
								return e
							}
						}
					}

					for _, path := range []string{a.Config.API.OperationsPath, a.Config.API.OperationsPath + ".tmp"} {
						raw, readError := os.ReadFile(path)
						if os.IsNotExist(readError) {
							continue
						}
						if readError != nil {
							return readError
						}
						clean, e := purgeConfigurationJSON(raw, match)
						if e != nil {
							return e
						}
						if !bytes.Equal(raw, clean) {
							if e = protection.ReplaceFile(ctx, path, clean); e != nil {
								return e
							}
						}
					}
					return nil
				}()
				if e != nil {
					return e
				}
				i.Progress[key] = "complete"
				if e = persist(i); e != nil {
					return e
				}
			}
			return nil
		}()
		if e != nil {
			return e
		}
	}
	if progressError != nil {
		return progressError
	}
	if e = setPhase("verifying", "configuration"); e != nil {
		return e
	}
	// Registry snapshots can contain seed URLs and custom pipeline parameters.
	w.mu.Lock()
	for _, r := range w.records {
		if e := purgeRecordSources(r, match); e != nil {
			w.mu.Unlock()
			return e
		}
	}

	e = w.saveLocked()
	w.mu.Unlock()
	if e != nil {
		return e
	}
	// Private migration copies are owned by this application; sanitize JSON files.
	e = filepath.WalkDir(filepath.Join(w.root, "migration-backups"), func(path string, d os.DirEntry, walkErr error) error {
		if os.IsNotExist(walkErr) {
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if d.Type()&os.ModeType != 0 {
			return fmt.Errorf("unsupported configuration backup file")
		}
		raw, e := os.ReadFile(path)
		if e != nil {
			return e
		}
		clean, e := purgeBackupJSON(raw, match)
		if e != nil {
			return fmt.Errorf("configuration backup %s: %w", filepath.Base(path), e)
		}
		if !bytes.Equal(bytes.TrimSpace(raw), bytes.TrimSpace(clean)) {
			return protection.ReplaceFile(ctx, path, clean)
		}

		return nil
	})
	if e != nil {
		return e
	}
	i.Entries = nil
	i.State = "completed"
	i.Cleanup.Phase = "completed"
	i.Cleanup.Updated = time.Now().UTC()
	return persist(i)
}

// A slow feed download never holds up incident propagation. Only one scheduled
// download runs at a time, and stale downloads cannot overwrite an edited list.
func (w *Workspace) refreshProtectionFeed(list protection.List) {
	preview, e := protection.PreviewList(w.ctx, &http.Client{Timeout: 30 * time.Second}, list, &list)
	if e != nil {
		_ = w.protection.RecordFeedError(list.ID, list.URL, e.Error())
		return
	}
	current := w.protection.Configuration()
	lists := append([]protection.List{}, current.Lists...)
	found := false
	for n, l := range lists {
		if l.ID == list.ID && l.URL == list.URL && l.Version == list.Version && l.Enabled {
			preview.List.Name = l.Name
			preview.List.Refresh = l.Refresh
			preview.List.Enabled = l.Enabled
			lists[n] = preview.List
			found = true
			break
		}
	}
	if !found {
		return
	}
	if preview.List.Version == list.Version {
		_ = w.protection.Update(current.Revision, lists, current.Rules)
	} else {
		_ = w.protection.Activate(current.Revision, lists, current.Rules, preview.List)
	}
}

// Callers fence publication and stop outdated generators before removing files.
// A current, protection-filtered snapshot or generator may be preserved.
func removeProtectionAtlasArtifacts(reportPath string, preserve ...func(string) bool) error {
	prefix := filepath.Base(reportPath) + ".atlas.sqlite"
	dir := filepath.Dir(reportPath)
	f, err := os.Open(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		entries, err := f.ReadDir(128)
		if err != nil && err != io.EOF {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			filtered := prefix + filteredAtlasSuffix
			if name == prefix || name == prefix+"-wal" || name == prefix+"-shm" ||
				name == filtered || name == filtered+"-wal" || name == filtered+"-shm" ||
				(strings.HasPrefix(name, prefix+".") && (strings.HasSuffix(name, ".tmp") || strings.HasSuffix(name, ".tmp-journal"))) {
				path := filepath.Join(dir, name)
				if len(preserve) > 0 && preserve[0](path) {
					continue
				}
				if name == prefix || name == filtered {
					report.ForgetAtlas(path)
				}
				if e := os.Remove(path); e != nil && !os.IsNotExist(e) {
					return e
				}
			}
		}
		if err == io.EOF {
			break
		}
	}
	return f.Sync()
}

// Release snapshots and unfinished conversions. Reassessment itself must stay
// alive to apply its durable outbox and continue independent site review.
func (w *Workspace) cancelProtectionAnalyses() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for cid, r := range w.records {
		for _, op := range r.Operations {
			if op.State != "running" && op.State != "accepted" {
				continue
			}
			if op.Action == "text_prepare" || op.Action == "text_remove" || op.Action == "storage_audit" || op.Action == "history_convert" || (op.Action == "repeated_analyze" || op.Action == "trap_analyze") {
				if cancel := w.repeatedJobs[cid]; cancel != nil {
					cancel()
				}
				break
			}
		}
	}
}
