# Restricted-content reassessment and storage maintenance

## Policy

Workspace configuration → Restricted content supports phrase rules and version-2
context rules. A context rule requires one indicator from each of three groups
within its configured token window (default 32). URL, title, and body are evaluated
independently. Unicode, entities, punctuation, and HTML boundaries are normalized.
Ambiguous acronyms cannot alone satisfy the underage group. Exclusions in the
surrounding context produce a metadata-only review, without quarantine. Streaming
classification allows bounded lookahead for exclusions; EOF evaluates the tail.

An unchanged two-rule starter policy upgrades once. Edited rules, disabled rules,
and custom policies retain their settings. Policy schema metadata prevents older
binaries from starting against a contextual policy they cannot enforce. Matches
are suspected indicators, not determinations about criminal content. No automatic
external reporting or media classification is performed.

**Stored-content reassessment** selects a crawl/run, optional host, related-host
review depth (0–3), and candidate limit (1–10,000). Related candidates are captured
from recorded raw links, redirects, and family membership before cleanup. Each is
assessed independently. The crawl's separate restricted-content purge depth controls
incoming-link propagation; its default remains zero. Missing/oversized observations
and incomplete graph coverage remain visible. Reassessment never fetches destinations.

The operation checkpoints metadata and delivery receipts in the existing report
SQLite database. Cancellation/resume retains that selection. Rules changes require
a new operation. All surviving JSONL sinks (including compressed segments) are assessed; replay
receipts deduplicate overlapping copies. JSONL is preferred;
crawl/run-scoped Elasticsearch composite history is supported when JSONL is absent.
Indexed scrolls replay after restart; durable receipts prevent duplicate decisions.

## Recovery copies

Register project recovery copies with host, absolute path, format, and SHA256 under
Restricted content → Recovery copies. Local cleanup cannot certify an offline copy
on another computer: affected incidents remain `waiting_for_recovery` until all
registered copies have current verification proofs. This does not block unrelated
crawl work. Download the recovery policy and build the offline tool locally:

```sh
go build -o build/delver-maintenance ./cmd/delver-maintenance
./build/delver-maintenance -mode inventory -copy /absolute/project/backup.tar
./build/delver-maintenance -mode sanitize-copy -apply \
  -copy /absolute/project/backup.tar -format tar \
  -policy /private/recovery-policy.json \
  -frontier-parameters /private/original-frontier-parameters.json
```

The last argument is required only when a frontier is present. Use its exact
retained parameters; do not reconstruct queue/traversal settings from guesses.
Supported copies are JSONL, report SQLite, gzipped report SQLite, frontier directories,
and safe tar/tar.gz project archives. Live database locks are never bypassed.
Unknown destinations, unsafe archive entries, incomplete verification, and changing
source digests fail. Replacement is verified, journaled, and atomic; superseded
physical Badger values are removed by a verified compact copy. Import the emitted
metadata-only proof. This is operator verification of an explicit copy, not forensic
erasure or certification of externally managed backups.

## Frontier reclamation and audit

Resident frontier storage uses Pebble's automatic compaction. Value-log
reclamation settings and **Reclaim legacy storage** apply to the retained Badger
handoff source; the action is absent when that source has no database. Native
storage reports its allocated bytes without Badger discard estimates.

Resident audits use format 2: a short barrier pins the committed view of every
owner, then releases the owners before streaming namespace counts and a checksum
of primary live keys and values. No values, URLs or page content are exported.
Retained-version statistics and a decoded staged-record census are explicitly
unavailable in this format. The duplicate analyzer below accepts legacy format 1.

Physical garbage collection is independent of record expiration. Permanent retention
keeps live records; superseded versions may still be reclaimed. Guided and expert
configuration expose interval (default 30s), work budget (2s), and maximum files per
pass (32). One pass runs at a time. Cancellation and budgets are checked between
Badger's atomic file rewrites; a single rewrite can exceed the time budget. A pass
requires 64 MiB working headroom. Files are never removed manually.

Storage maintenance displays allocated/file bytes, **estimated** obsolete value-log
bytes, eligible-file estimates, session reclaimed bytes, duration, and errors. Session
reclamation is net allocated-byte reduction, not the discard estimate. Concurrent
writes can reduce observed savings. Use isolated copies for attribution.

**Download frontier audit** streams a single read snapshot from its owning process;
it does not copy changing database files or open another Badger instance. Long
snapshots retain versions while running. Budget temporary disk space before starting:
a compressed hash-only export plus SQLite grouping/index space are needed. At tens
of millions of staged records this can require many GiB; no fixed compression ratio
is assumed. Cancel by cancelling the download or its operation. Incomplete streams
are rejected; resuming requires a new snapshot and operation ID.

```sh
python3 scripts/analyze-frontier-audit.py /private/frontier-audit.jsonl.gz \
  --database /private/new-audit.sqlite --output /private/audit-counts.json
```

The analyzer counts canonical-URL duplicates, identical payloads, distinct origins,
traversal differences, receipt chunks, existing admissions, and better paths using
disk-backed grouping. Duplicate URLs alone are not safely discardable records.
No URL-level staging deduplication index or discard policy is introduced.

Large trap/repeated-family evidence uses a bounded versioned lossless codec; legacy
JSON remains readable. Genuinely identical encoded writes are suppressed. Evidence
windows, decisions, and traversal state are unchanged. Older binaries must not be
used with encoded frontier evidence.

## Compressed saved history

Opt-in **Compress closed history segments** retains an ordinary active append file.
Closed record-aligned gzip segments use a manifest with stable logical offsets and
source identity. Report imports, reassessment, repeated-page analysis, export, and
purge use the logical stream. Existing plain JSONL remains readable. Segment size
is 1–64 MiB (default 8 MiB); a single record can extend a segment past its target.
Custom sinks retain their interfaces and do not acquire implicit compression.

Pause or stop a run, then select **Convert stored history**. All supported JSONL
sinks are converted. Conversion waits for
conflicting imports/analysis, checkpoints completed segments, and atomically commits
only after all output is durable. Cancellation retains verified progress; appends
invalidate stale conversion checkpoints. Purge removes pending conversion copies
and rewrites segments under the protection write fence. Policy changes interrupt
conversion between chunks and remove unfinished copies. Background history readers
release their old source inodes before purge can report physical cleanup. Physical file offsets are
not logical history offsets: use Delver's readers rather than tailing segment files.

Deployment artifact pruning is separate and defaults to a dry run:

```sh
python3 scripts/prune-releases.py --root /opt/delver/releases \
  --active /opt/delver/releases/ACTIVE_SHA256 \
  --rollback /opt/delver/releases/ROLLBACK_SHA256
```

Only immediate SHA256-named release directories are candidates. Both selected
releases are retained. `--apply` deletes the listed obsolete directories.

## Validation

`make test-maintenance` runs targeted Go and Python regressions. All new Go tests
are selectable with `go test`; browser cases live in `workspace-maintenance.spec.js`.
`make test`, `make test-race`, `make test-static`, `make test-ui`, `make test-million`,
and `make test-million-disk` remain separate. Generated audits, downloaded policies,
private proofs, and benchmark evidence belong outside Git. No Tor workload is needed.

## Cleanup during crawling

Protection blocks and cancels affected destinations before physical cleanup.
Unrelated crawling continues during deletion and verification. Cleanup does not
change the run's desired state or resume an explicitly paused or stopped run.
Lifecycle commands interrupt physical cleanup at a cancellation boundary; its
persistent incident and captured targets remain available for retry.

`crawls/detail.cleanup` reports pending, running, failed, and recovery-copy work
separately from crawl lifecycle. Each entry includes the incident ID, error, and
current phase/destination, scanned-record count, start time, phase start, and last
progress time. Incident `progress` retains completed phase timings. Scanned
records are not deleted-URL counts. Local verification and verification of
registered recovery copies are separate completion conditions.

The crawl page places this status in **Operations → Cleanup**, separate from
command history. Network generation remains available during physical cleanup:
it filters currently blocked hosts before layout and records the destination
policy fingerprint in the snapshot. Policy changes invalidate older snapshots
and fence publication of a generation using outdated rules. Cleanup preserves
current filtered snapshots and active generators; stale snapshots and interrupted
generation files are still removed.

Frontier and queue cleanup use bounded transactions and verification passes.
JSONL cleanup builds a replacement alongside appends and locks the writer only
for a record-aligned final tail of at most 64 KiB and the durable commit. Plain
history remains plain; segmented history retains its recoverable manifest
format. Source generations change on replacement; delivery identities do not.
Compression rotation is deferred during the rewrite. Cancellation or a failed
pre-commit write leaves the source intact; a durable pending manifest is
recovered before subsequent appends.

Live object cleanup deletes identities belonging to affected deliveries and
tracked fetch handoffs. It does not sweep unreferenced files while new downloads
are being published. Startup and inactive-run reconciliation still remove orphan
response objects.

Custom protection participants retain their existing enforcement, purge, and
verification interfaces. Their constructor registration must additionally declare
`ProtectionSupport{ConcurrentCleanup: true, Configuration: ...}`. This asserts
that their cleanup methods safely overlap normal reads, writes, acknowledgments,
and cancellation. Unsupported participants are rejected rather than silently
running unsafe cleanup. Metadata-only declarations retain their existing contract.
