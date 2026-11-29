# Workspace API

The default application serves the embedded UI and JSON API at http://127.0.0.1:8080. Run `go run .` without a scenario file. Bindings and access control belong to the deployment boundary.

All workspace actions use POST JSON. Responses include `http_code`, `success`, optional `data`, and an `error` on failure. Mutations supply the current revision and an idempotency ID where supported. The frontend client implements the request shapes in `web/src/views/page/crawlApi.js`.

| Route | Purpose |
| --- | --- |
| `/crawls/defaults`, `/crawls/preview` | Guided defaults and validation preview |
| `/crawls/patch_fetch`, `/crawls/patch_queue_cache` | Prepare expert fetch/cache edits without saving or rounding custom JSON integers |
| `/crawls/list`, `/crawls/detail` | Saved crawls and run snapshots |
| `/crawls/create`, `/crawls/draft`, `/crawls/pipeline` | Create and prepare guided/custom configuration |
| `/crawls/activate`, `/crawls/start_run`, `/crawls/continue_run` | Activate draft, replace run, continue pending work |
| `/crawls/command` | Serialized lifecycle and queue-recovery commands |
| `/crawls/status`, `/crawls/operations` | Runtime state and operation journal |
| `/crawls/results` | Bounded current/historical result previews |
| `/crawls/duplicate`, `/crawls/archive`, `/crawls/delete` | Definition management and confirmed deletion |
| `/workspace/settings` | Revision-checked aggregate execution limits |

`/crawler/*`, `/dashboard/*`, and legacy dashboard routes return 404. There is no WebSocket subscription listener. Elasticsearch indexing, log search, and scoped log deletion remain supported by the pipeline and gateway interfaces.

See [workspace](workspace.md) for persistence, credentials, log deletion, and migration semantics. Synthetic requests and real-server fixtures are in `web/e2e` and `application` tests.

### Repeated-page families

These crawl endpoints accept `crawl_id` and an optional `run_id`:

- `/crawls/repeated_families`: bounded `query`, `after`, and `limit` listing;
  includes coverage, revision, and routing migration progress.
- `/crawls/repeated_members`: `family`, `query`, `after`, `limit` member inspection.
- `/crawls/repeated_override`: `family`, `exempt`, crawl `revision`, unique `id`.
  Returns the existing serialized operation record.
- `/crawls/repeated_analyze`: crawl `revision`, unique `id`; optional `resume`
  references an interrupted analysis operation. Progress, seek position, routing
  target, and projection target are persisted in the operation record.
- `/crawls/repeated_cancel`: `revision`, `operation_id` of the analysis to cancel.
  A repeated cancellation does not affect a subsequently started analysis.
- `/crawls/patch_repeated_pages`: `configuration_json` and a `settings` map keyed
  by frontier resource name. Returns exact server-patched `configuration_json`.

Graph generation accepts `options.fold_repeated_pages` (default false).
`/crawls/atlas_members` accepts `snapshot`, `host_id`, `query`, and `offset`; member
pages contain at most 100 hosts. Member-name search selects the displayed family.
Folded snapshots expose raw input counts, edge multiplicities, and internal edges.
Raw report edges remain the authority for restricted-content propagation.

See [repeated-page configuration and storage](repeated-pages.md).

### Search and saved records

The crawl views are **Crawl**, **Search**, **Network**, and **Logs**. `/search`
replaces `/report`; old page links redirect and retain `run_id`. `/network` retains
its existing snapshots. Crawl-wide statistics and repeated-page families appear
on Network. Run-history View opens Logs; Search opens the host explorer.

- `POST /crawls/host_report`: `crawl_id`, optional `run_id`, and exact `host`
  (hostname or HTTP(S) URL). Returns URL counts, raw incoming/outgoing/distinct
  connections, indexed fetch-attempt statistics and distributions, representative
  titles, recent records, classification and index coverage. Subdomains are
  independent hosts here. Neighborhood authority/bridge values are supplied by
  the existing graph analysis and labelled with its revision in the UI.
- `POST /crawls/records`: `crawl_id`, optional `run_id`, `all_runs`, `host`,
  `url_prefix`, `text`, `outcome` (`success` or `failed`), `http_status`, `from`,
  `to` (Unix seconds), `after`, and `limit` (default 50, maximum 200). Filters are
  combined with AND. Text is a literal-word AND search of titles and errors;
  SQL, regular expressions and Elasticsearch query syntax are not accepted.
  Results sort by timestamp, stable record key and run ID descending. `next` is
  an opaque cursor bound to the filters. Responses include run choices and
  per-run indexing state/coverage. Default scope is the latest run.

The additive saved-record schema lives in each existing report SQLite database.
It stores bounded response metadata and an FTS index, never page bodies, cookies
or arbitrary headers. Live writes share discovery transactions and reuse SQL
preparation within those transactions. Read queries do not scan output files.
Historical indexing resumes from bounded JSONL checkpoints; complete lines only
are consumed, oversized/malformed lines are counted, and file replacement or
truncation resets the cursor with idempotent replay. JSONL is preferred over a
mirrored Elasticsearch history. Without JSONL, only crawl/run-scoped composite
Elasticsearch records are eligible. Missing metadata stays unavailable.

Saved-record indexing does not change graph-history coverage or crawler state.
Protection removes both metadata and FTS entries, merges FTS tombstones before
cleanup verification, and fences late writes and historical imports. Crawl
removal deletes the report database with the other run data; Preserve crawl logs
continues to control the separate Elasticsearch copies.

`make test-records-million` validates indexed search and restart against a fresh
million-record fixture. `BenchmarkReportSavedRecordWrite` compares sparse and
link-rich deliveries through the normal Go benchmark runner. No live destination
fetches are needed for either workload.

### Protection cleanup status

`POST /crawls/detail` includes a `cleanup` array independently of `runtime.state`.
Entries contain `id`, `state`, optional `error`, and optional `progress`:
`phase`, `destination`, `processed`, `started`, `phase_started`, and `updated`.
`processed` counts records scanned in the current phase. A running crawl may
have active physical cleanup. `waiting_for_recovery` means local cleanup has
finished but registered recovery copies are not yet verified. Incident reports
also expose these measurements as `cleanup`, with completed phase timings in
`progress`. No new polling or command endpoint is required.
