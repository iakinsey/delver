# Trap detection and survey

The crawl views are **Crawl · Search · Network · Traps · Logs**. Traps lists
recorded findings for the selected run, with host, family, mechanism, status,
and time filters. Selecting a finding shows measurements, thresholds,
observation windows, transitions, URL examples, and a bounded recorded host
neighborhood. The graph contains observed links, not inferred navigation.

Configure detection and exemptions in the crawl editor. Existing definitions
do not acquire expanded detection merely by being opened. New guided
definitions enable the calibrated expanded detector. Custom pipelines must
explicitly enable supported native-frontier capabilities.

## Pattern-level findings

Expanded observations combine URL generation with redundant content or
repeated traversal ancestry. Confirmation requires independent evidence
groups in two non-overlapping observation windows. Numeric path components,
query-key sets, and repeated path blocks define narrow origin-local scopes;
the request URLs themselves are not rewritten. Literal paths remain distinct.

The enforcing content test uses an exact derived digest. Approximate content
similarity, recorded navigation cycles, and distribution anomalies remain observations; they cannot alone
exclude a pattern. URL generation requires continuing new destinations, not
merely numeric URLs or a calendar-shaped path. Shared software, enclosure,
hostname prefixes, and a repeated document with fixed links are insufficient.

Confirmed patterns retain their pending URLs. Eligible patterns on the same
origin remain schedulable. Exemptions restore pending work without changing
its recorded depth, hops, or sequence. Restricted-content enforcement remains
independent and cannot be overridden by a trap exemption.

## Trap survey

`trap_survey` is a fifth traversal strategy for the native origin-first
frontier. Its default split is 70% investigation and 30% exploration, with
borrowing when either stream has no eligible work. Investigation rotates
families before sites and origins, so a large family does not gain one turn
for each of its member hosts. Existing retry and repeated-work shares,
origin pacing, and execution limits still apply.

Probe budgets count logical deliveries, including queued and in-flight
reservations, rather than counting retries as new probes. Defaults are 20
deliveries per pattern, 40 per site, 100 per family, 20 sampled sites per
family, and 10 observations without new characterization. The editor exposes
these values. Delivery limits support 1–4096; the family site limit supports
1–256. These bounds keep accounting within one bounded durable record.

Budget exhaustion stops additional investigation of that scope. It is not
evidence that a site is a trap. Holds are reversible: changing the survey
budget generation or leaving survey mode restores survey-held scheduling.
Automatic trap suppression is controlled independently.

The Traps report distinguishes classification from sampling status. Pattern
and site counters include outstanding logical reservations. Family counters
are snapshots observed when admitting that finding's probe, rather than live
workspace totals. Request-rate metrics continue to count transport attempts
separately from logical probe budgets. Additional samples with unchanged
matched mechanisms do not reset the no-new-characterization counter.

An in-flight delivery completes against its original budget generation and
settings after an edit or restart. Disabling survey does not abandon its
reservation. A protected family member invalidates the derived family budget;
it does not identify other members as restricted or prevent their cleanup-safe
accounting from continuing.

## Stored analysis and retention

**Analyze stored results** streams surviving records through the same derived
observation path as live extraction. It supports cancellation and checkpoint
resume. Missing or oversized observations stay unavailable; analysis does not
fetch missing pages. Current live observations take precedence over older
history.

Profiles contain bounded hashes, measurements, and existing URL identities.
They add no retained page body, complete token sequence, or plaintext n-gram
index. Text-retention settings, protection checks, and final write fences
continue to apply.

Workspace schema **8** and native frontier format **31** fence readers that do
not understand expanded settings and evidence. The migration reader and reverse
projection retain pattern findings, exemptions, holds, probe budgets and replay
receipts. Shard movement preserves this state under the existing ownership
fence. Reverse projection is not permission to run a binary that rejects the
workspace schema; such a binary must not be forced to open the workspace.

Legacy report findings are projected in bounded batches. The Traps view shows
indexing status and continues requesting batches until the projection is done.

## Research and reproducible checks

The design uses ideas from validated URL equivalence in
[DUST](https://webee.technion.ac.il/people/zivby/papers/dust/dust.www2007.pdf),
content/ancestry checks in
[Heritrix](https://heritrix.readthedocs.io/en/latest/bean-reference.html), and
[near-duplicate crawling research](https://research.google/pubs/detecting-near-duplicates-for-web-crawling/).
These sources motivate signals; they do not establish a universal detector.

The original cross-site trap corpus is retained. Expanded calibration and
evaluation manifests are separate under `trap/testdata/pattern-*.json`.
Run `go test ./trap -run TestExpandedTrapControlledCorpus -v` for the controlled
corpus, `go -C originfrontier test . -run 'TestSurvey|TestNativeSurvey|TestPattern'`
for scheduling/accounting regressions, and
`npm --prefix web run test:browser -- workspace-traps.spec.js` for the new
desktop/mobile browser scenarios. These use synthetic fixtures without Tor.

`go test ./content -run TestExpandedCorpusThroughRetentionAndHistoricalEvidence`
also exercises both manifests using real text sketches and retained evidence,
with text retention disabled. Corpus acceptance applies to these controlled
cases; it does not establish a universal crawler-trap classifier. Uncalibrated
signals remain observational.
