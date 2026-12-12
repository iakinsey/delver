package crawler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	next "github.com/iakinsey/delver/originfrontier"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iakinsey/delver/application"
	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

func migrationWorkspaceCall(t *testing.T, w *application.Workspace, action string, params interface{}) map[string]interface{} {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	result, err := w.HandleCrawls(context.Background(), action, raw)
	if err != nil {
		t.Fatal(action, err)
	}
	raw, err = json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]interface{}
	if err = json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestWorkspaceOriginMigrationPreservesIdentityReportAndLegacyBacklog(t *testing.T) {
	for _, failAfterCommit := range []bool{false, true} {
		t.Run(fmt.Sprint("fail-after-commit=", failAfterCommit), func(t *testing.T) { testWorkspaceOriginMigration(t, failAfterCommit, false) })
	}
}

type migrationPostcommitFailure struct{ *next.PagedQueue }

type archivePostrenameFailure struct{ *nativeArchive }

func (a *archivePostrenameFailure) Retire(ctx context.Context) error {
	if err := a.nativeArchive.Retire(ctx); err != nil {
		return err
	}
	return errors.New("injected failure after native directory retirement")
}

func TestWorkspaceReverseResumesAfterNativeDirectoryRetirement(t *testing.T) {
	testWorkspaceOriginMigration(t, false, true, true)
}

type reverseDeliveryPostcommitFailure struct {
	*next.PagedQueue
	terminal bool
}

func (q *reverseDeliveryPostcommitFailure) RestoreLegacyWork(ctx context.Context, job string, source *frontier.MigrationSource, destination queue.Queue, after string, deliveries bool, checkpoint func(string, int64) error) error {
	if deliveries && !q.terminal {
		return q.PagedQueue.RestoreLegacyWork(ctx, job, source, destination, after, true, func(string, int64) error { return errors.New("injected failure after reverse delivery commit") })
	}
	return q.PagedQueue.RestoreLegacyWork(ctx, job, source, destination, after, deliveries, checkpoint)
}

func (q *reverseDeliveryPostcommitFailure) RestoreLegacyTerminals(ctx context.Context, job string, source *frontier.MigrationSource, after string, checkpoint func(string, int64) error) error {
	if q.terminal {
		return q.PagedQueue.RestoreLegacyTerminals(ctx, job, source, after, func(string, int64) error { return errors.New("injected failure after terminal commit") })
	}
	return q.PagedQueue.RestoreLegacyTerminals(ctx, job, source, after, checkpoint)
}

func (q *migrationPostcommitFailure) ImportPrimaryMigrationPage(ctx context.Context, id string, page frontier.PrimaryMigrationPage) error {
	if err := q.PagedQueue.ImportPrimaryMigrationPage(ctx, id, page); err != nil {
		return err
	}
	return errors.New("injected failure after durable shard commit")
}

func TestWorkspaceOriginMigrationKeepsDetectorHistory(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) { testWorkspaceOriginMigration(t, fail, true) })
	}
}

func TestWorkspaceOriginMigrationInvalidatesQuarantinedDetectorHistory(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) { testWorkspaceOriginMigration(t, fail, true, false, true) })
	}
}

func testWorkspaceOriginMigration(t *testing.T, failAfterCommit, withHistory bool, retirementFault ...bool) {
	injectRetirement := len(retirementFault) > 0 && retirementFault[0]
	protectedHistory := len(retirementFault) > 1 && retirementFault[1]
	RegisterNative()
	ctx := context.Background()
	root := t.TempDir()
	options := application.Options{DataDirectory: root, MaintenanceOnly: true}
	w, err := application.NewWorkspace(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	d := application.DefaultCrawlDefinition()
	d.Seeds = []string{"https://fixture.test/"}
	d.Termination.WhenDrained = true
	d.Retention = frontier.Retention{CleanupInterval: frontier.Lifetime(time.Minute), CleanupBatchSize: 128}
	created := migrationWorkspaceCall(t, w, "create", map[string]interface{}{"definition": d})
	cid := created["id"].(string)
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	registryPath := filepath.Join(root, "crawls.json")
	raw, err := os.ReadFile(registryPath)
	if err != nil {
		t.Fatal(err)
	}
	var registry map[string]json.RawMessage
	if err = json.Unmarshal(raw, &registry); err != nil {
		t.Fatal(err)
	}
	var crawls map[string]application.CrawlRecord
	if err = json.Unmarshal(registry["crawls"], &crawls); err != nil {
		t.Fatal(err)
	}
	const rid = "migration-run"
	record := crawls[cid]
	record.Runs = []application.CrawlRun{{ID: rid, Version: 1, State: "stopped", Desired: "stopped", Definition: d}}
	crawls[cid] = record
	registry["crawls"], _ = json.Marshal(crawls)
	raw, _ = json.Marshal(registry)
	if err = os.WriteFile(registryPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	runRoot := filepath.Join(root, "crawls", cid, "runs", rid)
	params := frontier.StoreParams{Path: filepath.Join(runRoot, "frontier"), Retention: d.Retention}
	source, err := frontier.OpenStore(params)
	if err != nil {
		t.Fatal(err)
	}
	urls := make([]report.URL, 257)
	for n := range urls {
		uri := fmt.Sprintf("https://fixture.test/%d", n)
		urls[n] = report.URL{URI: uri}
		if err = source.Admit(ctx, message.FetcherRequest{URI: uri, ScopeRoot: "https://fixture.test/", Depth: 2, Hops: 1}); err != nil {
			t.Fatal(err)
		}
	}
	// A durable analysis still belongs to the old downstream queue. Its
	// request must not also become fresh native fetch work during cutover.
	pending, _, err := source.Pending(ctx, "", 1)
	if err != nil || len(pending) != 1 {
		t.Fatal(pending, err)
	}
	reserved, err := source.Reserve(ctx, pending[0])
	if err != nil {
		t.Fatal(err)
	}
	if err = source.Published(reserved); err != nil {
		t.Fatal(err)
	}
	analyzedPath := filepath.Join(runRoot, "analyzed", "1-1-1-saved")
	if err = os.MkdirAll(filepath.Dir(analyzedPath), 0700); err != nil {
		t.Fatal(err)
	}
	response, err := json.Marshal(message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: reserved.Request, HTTPCode: 200, Success: true, Timestamp: 1}})
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := json.Marshal(types.Message{ID: "legacy-analyzed", Message: response})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(analyzedPath, envelope, 0600); err != nil {
		t.Fatal(err)
	}
	if err = source.StageDiscovery(ctx, "old-delivery", []message.FetcherRequest{{URI: "https://staged.test/"}}); err != nil {
		t.Fatal(err)
	}
	if err = source.Close(); err != nil {
		t.Fatal(err)
	}

	var historyFamily repetition.FamilyState
	if withHistory {
		legacy, e := frontier.OpenMigrationSource(params)
		if e != nil {
			t.Fatal(e)
		}
		fixturePolicy, e := protection.Open(filepath.Join(root, "protection.sqlite"))
		if e != nil {
			legacy.Close()
			t.Fatal(e)
		}
		legacy.SetProtection(fixturePolicy)
		sig := make(trap.HashVector, 64)
		for n := range sig {
			sig[n] = uint64(n + 1)
		}
		profile := repetition.Profile{URI: "https://history-source.test/page", Site: "history-source.test", Event: "old-delivery", Timestamp: 1, Structure: sig, Text: trap.HashVector{1, 2, 3}, Destinations: repetition.DestinationVector{1, 2, 3}}
		historyFamily = repetition.FamilyState{Family: repetition.Family{ID: repetition.ProfileFamilyID(profile), Epoch: repetition.SettingsEpoch(*d.RepeatedPages), Representative: profile.URI, Sites: 3, SupportSites: 3, Observations: 3, Confirmed: true, Exempt: true}, Prototype: profile}
		for n := 0; n < 3; n++ {
			name := fmt.Sprintf("history-source-%d.test", n)
			historyFamily.Evidence = append(historyFamily.Evidence, repetition.Evidence{Site: name, Observation: repetition.Observation{URI: "https://" + name + "/page", Event: fmt.Sprintf("legacy-%d", n), Timestamp: int64(n + 1), Family: historyFamily.ID, Eligible: true}})
		}
		state := repetition.SiteState{Host: repetition.Host{Site: historyFamily.Evidence[0].Site, Epoch: historyFamily.Epoch, Family: historyFamily.ID, URI: historyFamily.Evidence[0].URI, Samples: 1, Eligible: 1, Dominance: 1}, Window: []repetition.Observation{historyFamily.Evidence[0].Observation}}
		f, _ := json.Marshal(historyFamily)
		siteRaw, _ := json.Marshal(state)
		rows := []frontier.ReplayDetectorRecord{{Key: "repeated/family/" + historyFamily.ID, Value: f}, {Key: "repeated/site/" + state.Site, Value: siteRaw}, {Key: "repeated/member/" + historyFamily.ID + "/" + state.Site, Value: json.RawMessage("9007199254740993")}}
		if protectedHistory {
			dirtyProfile := profile
			dirtyProfile.URI, dirtyProfile.Site = "https://quarantined-history.test/", "quarantined-history.test"
			dirtyProfile.Structure = append(trap.HashVector(nil), profile.Structure...)
			dirtyProfile.Structure[0]++
			dirty := repetition.FamilyState{Family: repetition.Family{ID: repetition.ProfileFamilyID(dirtyProfile), Epoch: historyFamily.Epoch, Confirmed: true, Sites: 3}, Prototype: dirtyProfile}
			dirty.Evidence = []repetition.Evidence{{Site: "surviving-history.test", Observation: repetition.Observation{URI: "https://surviving-history.test/", Family: dirty.ID, Eligible: true}}}
			dirtySite := repetition.SiteState{Host: repetition.Host{Site: "surviving-history.test", URI: "https://surviving-history.test/", Epoch: dirty.Epoch, Family: dirty.ID}, Window: []repetition.Observation{dirty.Evidence[0].Observation}}
			dirtyRaw, _ := json.Marshal(dirty)
			dirtySiteRaw, _ := json.Marshal(dirtySite)
			rows = append(rows, frontier.ReplayDetectorRecord{Key: "repeated/family/" + dirty.ID, Value: dirtyRaw}, frontier.ReplayDetectorRecord{Key: "repeated/site/" + dirtySite.Site, Value: dirtySiteRaw}, frontier.ReplayDetectorRecord{Key: "repeated/member/" + dirty.ID + "/" + dirtySite.Site, Value: json.RawMessage("1")})
		}
		if e = legacy.RestoreNativeEvidence(ctx, "fixture", "history", rows); e != nil {
			legacy.Close()
			t.Fatal(e)
		}
		if e = legacy.Close(); e != nil {
			t.Fatal(e)
		}
		if protectedHistory {
			if _, e = fixturePolicy.Trigger("https://quarantined-history.test/", "synthetic", cid, rid, 0); !errors.Is(e, protection.ErrBlocked) {
				t.Fatal(e)
			}
		}
		if e = fixturePolicy.Close(); e != nil {
			t.Fatal(e)
		}
	}
	ledger, err := report.Open(filepath.Join(runRoot, "state.json.report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	if err = ledger.Discover(ctx, urls); err != nil {
		t.Fatal(err)
	}
	before, err := ledger.Counts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = ledger.Close(); err != nil {
		t.Fatal(err)
	}
	w, err = application.NewWorkspace(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if failAfterCommit {
		application.RegisterResourceWithRuntime("origin_frontier", func(ctx context.Context, raw json.RawMessage, deps application.RuntimeDependencies) (interface{}, error) {
			resource, err := openNativeResource(ctx, raw, deps)
			if err != nil {
				return nil, err
			}
			return &migrationPostcommitFailure{PagedQueue: resource.(*next.PagedQueue)}, nil
		}, application.ContentMetadataOnly, application.ProtectionSupport{ConcurrentCleanup: true, Configuration: func(raw json.RawMessage, _ func(string) bool) (json.RawMessage, error) { return raw, nil }})
		t.Cleanup(RegisterNative)
	}
	if injectRetirement {
		application.RegisterResourceWithRuntime("origin_frontier_archive", func(ctx context.Context, raw json.RawMessage, deps application.RuntimeDependencies) (interface{}, error) {
			resource, err := openNativeArchive(ctx, raw, deps)
			if err != nil {
				return nil, err
			}
			return &archivePostrenameFailure{resource.(*nativeArchive)}, nil
		}, application.ContentMetadataOnly, application.ProtectionSupport{ConcurrentCleanup: true, Configuration: func(raw json.RawMessage, _ func(string) bool) (json.RawMessage, error) { return raw, nil }})
		t.Cleanup(RegisterNative)
	}
	migrationWorkspaceCall(t, w, "command", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": created["revision"], "id": "migrate", "action": "frontier_migrate"})
	deadline := time.Now().Add(15 * time.Second)
	var finished map[string]interface{}
	for time.Now().Before(deadline) {
		operations := migrationWorkspaceCall(t, w, "operations", map[string]interface{}{"crawl_id": cid})
		for _, value := range operations {
			op := value.(map[string]interface{})
			if op["id"] == "migrate" && (op["state"] == "completed" || op["state"] == "failed") {
				finished = op
			}
		}
		if finished != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	if failAfterCommit {
		if finished == nil || finished["state"] != "failed" {
			t.Fatal("missing injected migration failure", finished)
		}
		detail := migrationWorkspaceCall(t, w, "detail", map[string]interface{}{"crawl_id": cid})
		interrupted := detail["runs"].([]interface{})[0].(map[string]interface{})
		if interrupted["frontier_migration"] != "migrate" || interrupted["frontier_backend"] != nil {
			t.Fatal("incomplete migration was activated", interrupted)
		}
		if err = w.Close(); err != nil {
			t.Fatal(err)
		}
		RegisterNative()
		w, err = application.NewWorkspace(ctx, options)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		migrationWorkspaceCall(t, w, "command", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": created["revision"], "id": "resume", "resume": "migrate", "action": "frontier_migrate"})
		finished = nil
		deadline = time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			operations := migrationWorkspaceCall(t, w, "operations", map[string]interface{}{"crawl_id": cid})
			for _, value := range operations {
				op := value.(map[string]interface{})
				if op["id"] == "resume" && (op["state"] == "completed" || op["state"] == "failed") {
					finished = op
				}
			}
			if finished != nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if finished == nil || finished["state"] != "completed" {
		t.Fatal("migration did not complete", finished)
	}
	detail := migrationWorkspaceCall(t, w, "detail", map[string]interface{}{"crawl_id": cid})
	runs := detail["runs"].([]interface{})
	run := runs[0].(map[string]interface{})
	if len(runs) != 1 || run["id"] != rid || run["frontier_backend"] != application.OriginFrontierBackend || run["desired"] != "stopped" || run["frontier_migration"] != nil {
		t.Fatal("run identity or activation changed", run)
	}
	migration := finished["maintenance"].(map[string]interface{})
	if (migration["records"].(float64) < 257 || !withHistory && migration["records"] != float64(257)) || migration["shadow_records"] != float64(256) || migration["deliveries_prepared"] != true || migration["complete"] != true {
		t.Fatal(migration)
	}
	retained, err := os.ReadFile(analyzedPath)
	if err != nil || string(retained) != string(envelope) {
		t.Fatal("migration consumed or rewrote downstream delivery", err)
	}
	cold, err := frontier.OpenMigrationSource(params)
	if err != nil {
		t.Fatal(err)
	}
	counts, err := cold.Counts()
	if err != nil || counts["deferred_discoveries"] != 1 {
		t.Fatal("lost legacy staged backlog", counts, err)
	}
	cold.Close()
	ledger, err = report.Open(filepath.Join(runRoot, "state.json.report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	after, err := ledger.Counts(ctx)
	if err != nil || after.Known != before.Known || after.Visited != before.Visited {
		t.Fatal("report counts changed", before, after, err)
	}
	active, err := ledger.NativeURLAccountingActive(ctx)
	if err != nil || !active {
		t.Fatal("native receipt accounting was not activated", active, err)
	}
	families := migrationWorkspaceCall(t, w, "repeated_families", map[string]interface{}{"crawl_id": cid, "run_id": rid, "limit": 20})
	rows, ok := families["families"].([]interface{})
	expectedFamilies := 0
	if withHistory {
		expectedFamilies = 1
	}
	if !ok || len(rows) != expectedFamilies {
		t.Fatal("migrated run family inspection unavailable", families)
	}
	if withHistory {
		family := rows[0].(map[string]interface{})
		expectedRecords := float64(3)
		if protectedHistory {
			if migration["detector_invalidated"] != float64(3) || migration["classifications_complete"] != true {
				t.Fatal("quarantined evidence was not invalidated and reconciled", migration)
			}
		}
		if family["id"] != historyFamily.ID || family["exempt"] != true || family["observations"] != float64(3) || family["support_sites"] != float64(3) || migration["detectors_complete"] != true || migration["detector_records"] != expectedRecords {
			t.Fatal("migration changed historical family", family, migration)
		}
	}
	preview := migrationWorkspaceCall(t, w, "pipeline", map[string]interface{}{"crawl_id": cid})
	var pipeline config.Application
	if err = json.Unmarshal([]byte(preview["configuration_json"].(string)), &pipeline); err != nil {
		t.Fatal(err)
	}
	native := false
	for _, resource := range pipeline.Resources {
		if resource.Name == "requests" {
			native = resource.Type == "origin_frontier"
		}
	}
	if !native {
		t.Fatal("preview substituted the legacy frontier after migration")
	}
	if !withHistory {
		verifyNativeStoredRepeatedOperation(t, w, cid, rid, pipeline)
	}
	// Exercise the actual closed-run administrative path, not a stand-in
	// legacy store. Restoring must durably update both owners and the ledger.
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	policy, err := protection.Open(filepath.Join(root, "protection.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	pipeline.Config.HTTPClient.Protection = policy
	var nativeParams json.RawMessage
	for _, res := range pipeline.Resources {
		if res.Name == "requests" {
			nativeParams = res.Parameters
		}
	}
	resource, err := openNativeResource(ctx, nativeParams, application.RuntimeDependencies{Reporter: ledger, Configuration: pipeline.Config})
	if err != nil {
		policy.Close()
		t.Fatal(err)
	}
	owner := resource.(*next.PagedQueue)
	if counts, e := owner.Counts(); e != nil || counts["dispatched"] != 1 {
		owner.Close()
		policy.Close()
		t.Fatal("migration lost consumed request budget", counts, e)
	}
	if metrics := owner.Performance(); metrics["native_cold_active_shards"] != 4 {
		owner.Close()
		policy.Close()
		t.Fatal("ordinary migration/startup did not prepare reusable receipt caches", metrics["native_cold_active_shards"])
	}
	if err = owner.ImportLegacyTrapDecisions(ctx, []frontier.TrapDecision{{Site: "fixture.test", Family: "stored-family", Reason: "repeated_structure_and_discovery_with_low_novelty", At: time.Unix(10, 0), Sites: 3, Settings: *d.Traps}}); err != nil {
		t.Fatal(err)
	}
	for turn := 0; turn < 100; turn++ {
		debt, e := owner.ProjectReports(ctx)
		if e != nil {
			t.Fatal(e)
		}
		if debt == 0 {
			break
		}
		if turn == 99 {
			t.Fatal("trap projection did not drain")
		}
	}
	if n, e := owner.Discover(ctx, []message.FetcherRequest{{URI: "https://post-activation-seed.test/"}}, true); e != nil || n != 1 {
		t.Fatal("post-activation discovery failed", n, e)
	}
	if e := ledger.Discover(ctx, []report.URL{{URI: "https://post-activation-seed.test/"}}); e != nil {
		t.Fatal("post-activation seed reporting failed", e)
	}
	post := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "https://post-activation-completed.test/", RequestID: "post-activation-delivery"}, HTTPCode: 200, Success: true, Timestamp: 123}}
	child := message.FetcherRequest{URI: "https://post-activation-completed.test/child", Origin: post.URI, Depth: 1, Hops: 0}
	if handled, e := owner.CommitAnalysis(ctx, "post-activation-analysis", post, []message.FetcherRequest{child}, []report.URL{{URI: child.URI, Origin: post.URI}}); e != nil || !handled {
		t.Fatal("post-activation completion failed", handled, e)
	}
	before.Known += 3
	before.Visited++
	if err = owner.Close(); err != nil {
		t.Fatal(err)
	}
	if err = policy.Close(); err != nil {
		t.Fatal(err)
	}
	w, err = application.NewWorkspace(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	input, _ := json.Marshal(map[string]interface{}{"crawl_id": cid, "run_id": rid, "site": "fixture.test"})
	result, err := w.HandleCrawls(ctx, "trap_restore", input)
	if err != nil {
		t.Fatal("native trap restore failed", err)
	}
	decisions, ok := result.([]frontier.TrapDecision)
	if !ok || len(decisions) != 0 {
		t.Fatal("restored exclusion remained visible", result)
	}
	after, err = ledger.Counts(ctx)
	if err != nil || after.Known != before.Known || after.Visited != before.Visited {
		t.Fatal("restoration changed crawl counts", before, after, err)
	}
	// Reverse through the actual workspace operation after native activation,
	// including the administrative exemption made above. No workers or network
	// requests are started by either direction of the migration.
	if err = ledger.Close(); err != nil {
		t.Fatal(err)
	}
	if failAfterCommit {
		application.RegisterResourceWithRuntime("origin_frontier", func(ctx context.Context, raw json.RawMessage, deps application.RuntimeDependencies) (interface{}, error) {
			resource, err := openNativeResource(ctx, raw, deps)
			if err != nil {
				return nil, err
			}
			return &reverseDeliveryPostcommitFailure{PagedQueue: resource.(*next.PagedQueue), terminal: withHistory}, nil
		}, application.ContentMetadataOnly, application.ProtectionSupport{ConcurrentCleanup: true, Configuration: func(raw json.RawMessage, _ func(string) bool) (json.RawMessage, error) { return raw, nil }})
		t.Cleanup(RegisterNative)
	}
	migrationWorkspaceCall(t, w, "command", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": created["revision"], "id": "reverse-native", "action": "origin_restore"})
	deadline = time.Now().Add(20 * time.Second)
	var restored map[string]interface{}
	for time.Now().Before(deadline) {
		for _, value := range migrationWorkspaceCall(t, w, "operations", map[string]interface{}{"crawl_id": cid}) {
			op := value.(map[string]interface{})
			if op["id"] == "reverse-native" && (op["state"] == "completed" || op["state"] == "failed") {
				restored = op
			}
		}
		if restored != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if failAfterCommit || injectRetirement {
		if restored == nil || restored["state"] != "failed" {
			t.Fatal("reverse commit fault not surfaced", restored)
		}
		if err = w.Close(); err != nil {
			t.Fatal(err)
		}
		RegisterNative()
		w, err = application.NewWorkspace(ctx, options)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		migrationWorkspaceCall(t, w, "command", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": created["revision"], "id": "resume-reverse", "resume": "reverse-native", "action": "origin_restore"})
		restored = nil
		deadline = time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			for _, value := range migrationWorkspaceCall(t, w, "operations", map[string]interface{}{"crawl_id": cid}) {
				op := value.(map[string]interface{})
				if op["id"] == "resume-reverse" && (op["state"] == "completed" || op["state"] == "failed") {
					restored = op
				}
			}
			if restored != nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if restored == nil || restored["state"] != "completed" {
		t.Fatal("native reverse projection did not finish", restored)
	}
	detail = migrationWorkspaceCall(t, w, "detail", map[string]interface{}{"crawl_id": cid})
	run = detail["runs"].([]interface{})[0].(map[string]interface{})
	if run["id"] != rid || run["frontier_backend"] != nil || run["frontier_migration"] != nil || run["state"] != "stopped" {
		t.Fatal("reverse projection changed run identity", run)
	}
	archives, ok := run["frontier_archives"].([]interface{})
	if !ok || len(archives) != 1 {
		t.Fatal("retired metadata lost managed ownership", run)
	}
	if _, e := os.Stat(filepath.Join(runRoot, archives[0].(string), "ownership.json")); e != nil {
		t.Fatal("retired metadata missing", e)
	}
	if _, e := os.Stat(filepath.Join(runRoot, "origin-frontier")); !os.IsNotExist(e) {
		t.Fatal("retired resource still occupies active location", e)
	}
	cold, err = frontier.OpenMigrationSource(params)
	if err != nil {
		t.Fatal(err)
	}
	defer cold.Close()
	counts, err = cold.Counts()
	dispatched, dispatchErr := cold.DispatchCount()
	if err != nil || counts["deferred_discoveries"] < 1 || dispatchErr != nil || dispatched != 1 {
		t.Fatal("reverse projection lost legacy backlog or request budget", counts, err)
	}
	staged, e := cold.ReadStagedMigrationPage(ctx, "", 128)
	if e != nil {
		t.Fatal(e)
	}
	// Inspect all bounded pages because physical stage ordering is unrelated
	// to hostname order. Both new eligible URLs must survive the rollback.
	newPending := map[string]bool{}
	for {
		for _, entry := range staged.Entries {
			newPending[entry.Request.URI] = true
		}
		if staged.Done {
			break
		}
		staged, e = cold.ReadStagedMigrationPage(ctx, staged.Cursor, 128)
		if e != nil {
			t.Fatal(e)
		}
	}
	if !newPending["https://post-activation-seed.test/"] || !newPending[child.URI] {
		t.Fatal("rollback lost work created after activation")
	}
	if withHistory && failAfterCommit {
		if err = cold.Close(); err != nil {
			t.Fatal(err)
		}
		migrationWorkspaceCall(t, w, "command", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": created["revision"], "id": "migrate-again", "action": "frontier_migrate"})
		deadline = time.Now().Add(20 * time.Second)
		var remigrated map[string]interface{}
		for time.Now().Before(deadline) {
			for _, value := range migrationWorkspaceCall(t, w, "operations", map[string]interface{}{"crawl_id": cid}) {
				op := value.(map[string]interface{})
				if op["id"] == "migrate-again" && (op["state"] == "completed" || op["state"] == "failed") {
					remigrated = op
				}
			}
			if remigrated != nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if remigrated == nil || remigrated["state"] != "completed" {
			t.Fatal("fresh migration collided with retired state", remigrated)
		}
		detail = migrationWorkspaceCall(t, w, "detail", map[string]interface{}{"crawl_id": cid})
		run = detail["runs"].([]interface{})[0].(map[string]interface{})
		if run["id"] != rid || run["frontier_backend"] != application.OriginFrontierBackend || len(run["frontier_archives"].([]interface{})) != 1 {
			t.Fatal("remigration changed retained ownership", run)
		}
	}
}

func verifyNativeStoredRepeatedOperation(t *testing.T, w *application.Workspace, cid, rid string, pipeline config.Application) {
	t.Helper()
	var path string
	for _, worker := range pipeline.Workers {
		if worker.Type == "jsonl_sink" {
			var p struct{ Path string }
			if err := json.Unmarshal(worker.Parameters, &p); err != nil {
				t.Fatal(err)
			}
			path = p.Path
			break
		}
	}
	if path == "" {
		t.Fatal("fixture requires its configured saved-result sink")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	settings := repetition.Default()
	for i := 0; i < 3; i++ {
		uri := fmt.Sprintf("https://history-%d.test/page", i)
		sig := make(trap.HashVector, 64)
		for j := range sig {
			sig[j] = uint64(j + 1)
		}
		links := features.URIs{"https://destination.test/"}
		analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: uri, RequestID: types.UUID(fmt.Sprint(i))}, EffectiveURI: uri, Success: true, HTTPCode: 200, Timestamp: int64(i + 1)}, Features: map[string]interface{}{features.UrlField: links, features.TextField: "shared public information directory community documentation astronomy literature history", features.AdversarialField: features.Adversarial{Structure: &trap.Observation{Signature: sig, Tokens: 20}}}}
		evidence, err := repetition.PrepareEvidence(analysis, links, settings)
		if err != nil {
			t.Fatal(err)
		}
		analysis.AnalysisEvidence = &message.AnalysisEvidence{Version: 1, DeliveryID: fmt.Sprintf("stored-%d", i), Repeated: evidence}
		delete(analysis.Features, features.TextField)
		raw, _ := json.Marshal(analysis)
		line, _ := json.Marshal(types.Message{ID: fmt.Sprintf("stored-%d", i), MessageType: types.CompositeAnalysisType, Message: raw})
		if _, err := file.Write(append(line, '\n')); err != nil {
			file.Close()
			t.Fatal(err)
		}
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	for pass := 0; pass < 2; pass++ {
		detail := migrationWorkspaceCall(t, w, "detail", map[string]interface{}{"crawl_id": cid})
		id := fmt.Sprintf("native-stored-analysis-%d", pass)
		migrationWorkspaceCall(t, w, "repeated_analyze", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": detail["revision"], "id": id})
		deadline := time.Now().Add(15 * time.Second)
		complete := false
		for time.Now().Before(deadline) {
			operations := migrationWorkspaceCall(t, w, "operations", map[string]interface{}{"crawl_id": cid})
			for _, value := range operations {
				op := value.(map[string]interface{})
				if op["id"] != id {
					continue
				}
				if op["state"] == "failed" {
					t.Fatal("native saved-analysis operation failed", op)
				}
				if op["state"] == "completed" {
					progress := op["analysis"].(map[string]interface{})
					if progress["records"] != float64(3) || progress["complete"] != true {
						t.Fatal("incorrect native saved-analysis coverage", progress)
					}
					complete = true
				}
			}
			if complete {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !complete {
			t.Fatal("native saved-analysis operation did not finish")
		}
		families := migrationWorkspaceCall(t, w, "repeated_families", map[string]interface{}{"crawl_id": cid, "run_id": rid})
		rows := families["families"].([]interface{})
		if len(rows) != 1 {
			t.Fatal("stored analysis failed to form one family", families)
		}
		family := rows[0].(map[string]interface{})
		if family["confirmed"] != true || family["observations"] != float64(3) || family["support_sites"] != float64(3) {
			t.Fatal("stored replay lost or duplicated family evidence", family)
		}
	}
	families := migrationWorkspaceCall(t, w, "repeated_families", map[string]interface{}{"crawl_id": cid, "run_id": rid})
	familyID := families["families"].([]interface{})[0].(map[string]interface{})["id"]
	for pass, exempt := range []bool{true, false} {
		detail := migrationWorkspaceCall(t, w, "detail", map[string]interface{}{"crawl_id": cid})
		id := fmt.Sprintf("native-family-exemption-%d", pass)
		migrationWorkspaceCall(t, w, "repeated_override", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": detail["revision"], "family": familyID, "exempt": exempt, "id": id})
		deadline, complete := time.Now().Add(15*time.Second), false
		for time.Now().Before(deadline) {
			operations := migrationWorkspaceCall(t, w, "operations", map[string]interface{}{"crawl_id": cid})
			for _, value := range operations {
				op := value.(map[string]interface{})
				if op["id"] != id {
					continue
				}
				if op["state"] == "failed" {
					t.Fatal("native exemption workflow failed", op)
				}
				if op["state"] == "completed" {
					progress := op["progress"].(map[string]interface{})
					if progress["routing_complete"] != float64(1) || progress["projection_pending"] != float64(0) {
						t.Fatal("override completed before routing and projection", progress)
					}
					complete = true
				}
			}
			if complete {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !complete {
			t.Fatal("native exemption workflow did not finish")
		}
		families = migrationWorkspaceCall(t, w, "repeated_families", map[string]interface{}{"crawl_id": cid, "run_id": rid})
		family := families["families"].([]interface{})[0].(map[string]interface{})
		if family["exempt"] != exempt || family["observations"] != float64(3) {
			t.Fatal("override lost evidence or was not projected", family)
		}
	}
}

func TestWorkspaceNativeRequestBudgetCompletesWithPendingWorkPreserved(t *testing.T) {
	for _, test := range []struct {
		name        string
		termination application.Termination
	}{{"request-budget", application.Termination{WhenDrained: true, MaxRequests: 1}}, {"duration", application.Termination{Duration: "150ms"}}} {
		t.Run(test.name, func(t *testing.T) { testWorkspaceNativeTerminationPreservesPending(t, test.termination) })
	}
}

func testWorkspaceNativeTerminationPreservesPending(t *testing.T, termination application.Termination) {
	RegisterNative()
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		w.Header().Set("Content-Type", "text/html")
		if termination.Duration != "" {
			time.Sleep(20 * time.Millisecond)
			fmt.Fprintf(w, `<html><a href="/%d">Next</a></html>`, n)
		} else {
			fmt.Fprint(w, `<html><a href="/one">One</a><a href="/two">Two</a></html>`)
		}
	}))
	defer server.Close()
	root := t.TempDir()
	ctx := context.Background()
	options := application.Options{DataDirectory: root}
	w, e := application.NewWorkspace(ctx, options)
	if e != nil {
		t.Fatal(e)
	}
	d := application.DefaultCrawlDefinition()
	d.Seeds = []string{server.URL + "/"}
	d.Scope = "same_origin"
	d.Termination = termination
	d.RequestDelay = "0s"
	d.Traps.Enabled = false
	d.RepeatedPages.Mode = "off"
	d.Fetch.Mode = "fixed"
	d.Fetch.Concurrency = 2
	no := false
	d.Network.RespectRobots = &no
	created := migrationWorkspaceCall(t, w, "create", map[string]interface{}{"definition": d})
	cid := created["id"].(string)
	if e = w.Close(); e != nil {
		t.Fatal(e)
	}
	path := filepath.Join(root, "crawls.json")
	raw, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	var registry map[string]json.RawMessage
	if e = json.Unmarshal(raw, &registry); e != nil {
		t.Fatal(e)
	}
	var crawls map[string]application.CrawlRecord
	if e = json.Unmarshal(registry["crawls"], &crawls); e != nil {
		t.Fatal(e)
	}
	record := crawls[cid]
	record.Runs = []application.CrawlRun{{ID: "same-run", Version: 1, State: "paused", Desired: "paused", Definition: d, FrontierBackend: application.OriginFrontierBackend}}
	crawls[cid] = record
	registry["crawls"], _ = json.Marshal(crawls)
	registry["schema_version"] = json.RawMessage(`6`)
	raw, _ = json.Marshal(registry)
	if e = os.WriteFile(path, raw, 0600); e != nil {
		t.Fatal(e)
	}
	w, e = application.NewWorkspace(ctx, options)
	if e != nil {
		t.Fatal(e)
	}
	defer w.Close()
	migrationWorkspaceCall(t, w, "command", map[string]interface{}{"crawl_id": cid, "run_id": "same-run", "revision": created["revision"], "id": "resume", "action": "resume"})
	deadline := time.Now().Add(12 * time.Second)
	complete := false
	for time.Now().Before(deadline) {
		detail := migrationWorkspaceCall(t, w, "detail", map[string]interface{}{"crawl_id": cid})
		runs := detail["runs"].([]interface{})
		run := runs[0].(map[string]interface{})
		if run["state"] == "completed" {
			complete = true
			break
		}
		if run["state"] == "failed" {
			t.Fatal("native run failed", run)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !complete {
		t.Fatal("request budget did not complete with preserved pending frontier", migrationWorkspaceCall(t, w, "detail", map[string]interface{}{"crawl_id": cid}))
	}
	if termination.MaxRequests > 0 && requests.Load() != 1 {
		t.Fatal("workspace exceeded request budget", requests.Load())
	}
	// Switching the same native run to expert editing must preserve its owned
	// frontier, pending records and request budget rather than replacing storage.
	detail := migrationWorkspaceCall(t, w, "detail", map[string]interface{}{"crawl_id": cid})
	preview := migrationWorkspaceCall(t, w, "pipeline", map[string]interface{}{"crawl_id": cid})
	draft := migrationWorkspaceCall(t, w, "draft", map[string]interface{}{"crawl_id": cid, "revision": detail["revision"], "configuration_json": preview["configuration_json"]})
	migrationWorkspaceCall(t, w, "activate", map[string]interface{}{"crawl_id": cid, "revision": draft["revision"], "id": "expert-native"})
	complete = false
	deadline = time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		detail = migrationWorkspaceCall(t, w, "detail", map[string]interface{}{"crawl_id": cid})
		for _, raw := range detail["operations"].(map[string]interface{}) {
			op := raw.(map[string]interface{})
			if op["id"] == "expert-native" && op["state"] == "failed" {
				t.Fatal("expert native activation failed", op)
			}
		}
		run := detail["runs"].([]interface{})[0].(map[string]interface{})
		if run["id"] != "same-run" || run["frontier_backend"] != application.OriginFrontierBackend {
			t.Fatal("expert editing changed native run identity", run)
		}
		if run["state"] == "completed" && detail["expert_draft"] == nil {
			complete = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !complete {
		t.Fatal("expert native run did not settle", detail)
	}
	if termination.MaxRequests > 0 && requests.Load() != 1 {
		t.Fatal("expert editing reset the request budget", requests.Load())
	}
	if e = w.Close(); e != nil {
		t.Fatal(e)
	}
	// The authoritative native pages remain after the completed run closes.
	runRoot := filepath.Join(root, "crawls", cid, "runs", "same-run")
	policy, e := protection.Open(filepath.Join(root, "protection.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer policy.Close()
	q, e := next.OpenSpineQueue(ctx, filepath.Join(runRoot, "origin-frontier"), next.ReadyQueueOptions{Key: filepath.Join(runRoot, "origin-frontier"), Strategy: next.HostDiverse, MaxPending: 100000, HistoryBytes: 64 << 20, Policy: policy, MaxDispatches: termination.MaxRequests, NativeSourceRouting: true, NativeURLAccounting: true}, 4)
	if e != nil {
		t.Fatal(e)
	}
	defer q.Close()
	counts, e := q.Counts()
	if e != nil || counts["dispatched"] != requests.Load() || termination.MaxRequests > 0 && counts["pending_and_active"] != 2 || termination.Duration != "" && counts["pending_and_active"]+counts["routing_pending"] < 1 {
		t.Fatal("completion lost pending work or consumed budget", counts, e)
	}
}

func TestWorkspaceNewGuidedAndExpertPreviewDefaultToOwnedNativeFrontier(t *testing.T) {
	RegisterNative()
	for _, expert := range []bool{false, true} {
		t.Run(fmt.Sprintf("expert=%v", expert), func(t *testing.T) {
			var fetched atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fetched.Add(1)
				w.Header().Set("Content-Type", "text/html")
				fmt.Fprint(w, `<html><title>Controlled</title><a href="/pending">Next</a></html>`)
			}))
			defer server.Close()
			root := t.TempDir()
			options := application.Options{DataDirectory: root}
			w, err := application.NewWorkspace(context.Background(), options)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if w != nil {
					_ = w.Close()
				}
			}()
			d := application.DefaultCrawlDefinition()
			d.Seeds = []string{server.URL + "/"}
			d.Termination = application.Termination{WhenDrained: true, MaxRequests: 1}
			d.Traps.Enabled = false
			d.RepeatedPages.Mode = "off"
			d.Fetch.Mode = "fixed"
			d.Fetch.Concurrency = 2
			no := false
			d.Network.RespectRobots = &no
			created := migrationWorkspaceCall(t, w, "create", map[string]interface{}{"definition": d})
			cid := created["id"].(string)
			preview := migrationWorkspaceCall(t, w, "pipeline", map[string]interface{}{"crawl_id": cid})
			var app config.Application
			if err = json.Unmarshal([]byte(preview["configuration_json"].(string)), &app); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, res := range app.Resources {
				if res.Name == "requests" && res.Type == "origin_frontier" {
					found = true
				}
			}
			if !found {
				t.Fatal("new guided preview did not use native frontier")
			}
			revision := created["revision"]
			if expert {
				draft := migrationWorkspaceCall(t, w, "draft", map[string]interface{}{"crawl_id": cid, "revision": revision, "configuration_json": preview["configuration_json"]})
				revision = draft["revision"]
			}
			migrationWorkspaceCall(t, w, "activate", map[string]interface{}{"crawl_id": cid, "revision": revision, "id": "activate-empty-native"})
			var runID string
			deadline := time.Now().Add(12 * time.Second)
			for time.Now().Before(deadline) {
				detail := migrationWorkspaceCall(t, w, "detail", map[string]interface{}{"crawl_id": cid})
				runs, _ := detail["runs"].([]interface{})
				if len(runs) > 0 {
					run := runs[0].(map[string]interface{})
					if run["state"] == "failed" {
						t.Fatal("new native run failed", detail)
					}
					if run["state"] == "completed" {
						if run["frontier_backend"] != application.OriginFrontierBackend {
							t.Fatal("new native backend marker missing", run)
						}
						runID = run["id"].(string)
						break
					}
				}
				time.Sleep(25 * time.Millisecond)
			}
			if runID == "" || fetched.Load() != 1 {
				t.Fatalf("new native run did not complete at its budget: id=%q fetches=%d", runID, fetched.Load())
			}
			detail := migrationWorkspaceCall(t, w, "detail", map[string]interface{}{"crawl_id": cid})
			migrationWorkspaceCall(t, w, "continue_run", map[string]interface{}{"crawl_id": cid, "revision": detail["revision"], "id": "continue-native-pending"})
			continued := false
			deadline = time.Now().Add(12 * time.Second)
			for time.Now().Before(deadline) {
				detail = migrationWorkspaceCall(t, w, "detail", map[string]interface{}{"crawl_id": cid})
				run := detail["runs"].([]interface{})[0].(map[string]interface{})
				if run["id"] != runID || run["state"] == "failed" {
					t.Fatal("continuation lost native run", detail)
				}
				if run["continued"] == float64(1) && run["state"] == "completed" {
					continued = true
					break
				}
				time.Sleep(25 * time.Millisecond)
			}
			if !continued || fetched.Load() != 2 {
				t.Fatal("continuation failed to drain pending native work without replaying the seed", detail, fetched.Load())
			}
			if err = w.Close(); err != nil {
				t.Fatal(err)
			}
			w = nil
			if _, err = os.Stat(filepath.Join(root, "crawls", cid, "runs", runID, "origin-frontier", "ownership.json")); err != nil {
				t.Fatal(err)
			}
			w, err = application.NewWorkspace(context.Background(), options)
			if err != nil {
				t.Fatal(err)
			}
			detail = migrationWorkspaceCall(t, w, "detail", map[string]interface{}{"crawl_id": cid})
			if detail["runs"].([]interface{})[0].(map[string]interface{})["id"] != runID {
				t.Fatal("restart replaced run identity")
			}
		})
	}
}
