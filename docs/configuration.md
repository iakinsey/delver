# Configuration reference

An application JSON object has `config`, `resources`, and `workers`. Names must be unique within each collection. Built-in parameter fields and global configuration are checked strictly; misspellings are errors. Resource references are names, not nested objects. Validation checks queue wiring and built-in resource interface compatibility before startup.

Durations accept Go strings such as `"250ms"`, `"10s"`, or `"1h"`; numeric durations are nanoseconds. `max_poll_delay_ms` is an integer number of milliseconds. All paths are resolved relative to the current working directory unless stated otherwise.

## Global settings

| Section / field | Default / meaning |
| --- | --- |
| `workers.enabled` | `true`; enable worker execution |
| `workers.worker_counts` | CPU count × 8; default execution loops per ordinary worker; examples use 4 |
| `shutdown_timeout` | `30s` |
| `http_client.timeout` | `10s` per HTTP request |
| `http_client.user_agent` | `delver pre-alpha` |
| `http_client.max_retries` | 1 retry after the first attempt; range 0–10; transport errors, 429, and 5xx |
| `http_client.retry_delay` | `100ms`; initial exponential retry delay |
| `http_client.retry_max_delay` | `5s`; backoff cap, except explicit `Retry-After` |
| `http_client.max_response_bytes` | 16777216; maximum stored page body and parsed feed body |
| `http_client.per_origin_concurrency` | 2 |
| `http_client.request_delay` | `100ms` between scheduled starts per origin |
| `http_client.respect_robots` | `true`; deny when robots retrieval/parsing fails |
| `http_client.allowed_domains` | Empty: unrestricted; otherwise allow matching hostnames or registrable domains |
| `http_client.socks5_url` | Optional `host:port`, `socks5://`, or `socks5h://` URL; destination hostnames are resolved by the proxy |
| `http_client.http_proxy_url` | Optional HTTP/HTTPS proxy URL; configuring both proxy types is rejected |
| `http_client.require_proxy` | `false`; reject startup/requests without an explicit proxy |
| `http_client.allowed_host_suffixes` | Empty: unrestricted; otherwise exact hostname or dot-boundary suffix matches, enforced on all built-in requests including robots and redirects |
| `http_client.isolate_proxy_sessions` | `false`; generated per-run SOCKS authentication labels for proxies supporting session isolation; incompatible with supplied proxy login credentials |
| `robots.expiration` | `1h`; cached by scheme and host, checked on access |
| `robots.clear_expired_delay` | `1h`; periodic cleanup; lookup expiry also enforces freshness |
| `api.enabled`, `api.address` | `true`, `:8080`; examples disable the API unless needed |
| `api.allow_cors` | `true` |
| `streamer.enabled` | `false`; enabled legacy streaming destinations return an explicit migration error |
| `metrics.enabled` | `true`; metrics output requires a queue named `transformer_queue` |
| `persistent_map.gc_interval` | `5m` |
| `persistent_map.gc_discard_ratio` | `0.7`, strictly between 0 and 1 |
| `persistent_map.gc_err_threshold` | 2 consecutive real errors before maintenance stops; no-rewrite results do not count |
| `persistent_map.default_prefetch_size` | 64 |
| `countries_path`, `companies_path` | Data files beside the executable; set explicitly for deployments using mention extraction |
| `adversarial.subdomain_threshold` | 25 distinct subdomains |
| `adversarial.enumeration_threshold` | 1 |
| `default_save_interval` | `2m`; default persistent rolling-Bloom save interval, overridden by its explicit `save_interval` |

Proxy session labels are shared by workers in a runtime, stable for the same run storage path, and different for new runs. They are private runtime state, not a configurable session key. The proxy controls actual isolation. Guided crawl settings and an external SOCKS listener example are described in [the workspace guide](workspace.md#private-namespaces-and-slower-networks). Custom workers must use the runtime HTTP configuration to inherit its restrictions.

Retries use capped exponential backoff and honor `Retry-After`. A fetch's `success` means transport and storage succeeded; examine `http_code` separately. The effective URL is retained after redirects.

## Resources

Every resource has `name`, `type`, and a `parameters` object.

| Type | Parameters |
| --- | --- |
| `origin_frontier` | Resident request queue used by new guided runs. Required `path`; four physical shards by default. `cache_budget_mb` defaults to 64, range 16–1024 MiB, shared across shards. The guided compiler supplies traversal, retention, revisit and capacity settings. See the [resident frontier reference](../originfrontier/README.md). |
| `crawl_queue` | Required `path`, `crawl_id`; `max_attempts` defaults to 3; `recrawl_after` defaults to disabled; `cache_budget_mb` defaults to 64, range 16–1024 MiB. The budget bounds read-cache capacity; write buffers retain the existing transaction-size limit. Accepts only fetch requests. Exact persistent deduplication. |
| `file_queue` | Required `name`, `path`, `dlq_path` (distinct); optional `max_poll_delay_ms`, `max_size` (0 = unlimited), `max_attempts` (factory default 3), `reset` (enable claimed-record recovery), `resilient` (factory default true). Lower numeric priority runs first. |
| `channel_queue` | No parameters. Unbuffered transient queue, no retry persistence. |
| `timer` | Positive `delay`. Produces immediate and periodic timer messages; jobs normally create their own timer. |
| `filesystem_object_store` | Required `path`. Atomic body files. |
| `persistent_map` | Required `path`. Badger byte-key/value map. |
| `multi_host_map` | Required `base_path`. One Badger directory per registrable domain. |
| `bloom_filter` | Positive `max_n`, probability `0 < p < 1`. In-memory approximate membership. |
| `rolling_bloom_filter` | `max_n`, `p`, positive `bloom_count`, optional `path`, `save_interval`. Persists every retained generation. |

Custom pipelines can retain `crawl_queue` for request deduplication; new guided
runs use `origin_frontier`. Existing saved runs retain their configured backend.
Bloom filters are opt-in approximations: false positives can omit unseen pages.
`p: 0.001` is a reasonable example; `p: 1` is invalid.

A queue directory has one exclusive consumer owner. Do not share file, Badger or
Pebble directories between processes. The runtime starts queue pumps for
configured worker inboxes; terminal output queues remain readable without a
consumer claiming their records.

## Workers

Common fields: `name`, `type`, `inbox`, `outbox`, `count`, `manager`, `interval`, `parameters`. Omitted manager and `"worker"` both mean ordinary queue consumption. `"job"` supplies periodic timer messages, requires a positive interval, and defaults to one execution loop. Ordinary workers use the configured global count when `count` is omitted.

| Type | Parameters and behavior |
| --- | --- |
| `fixed_seed_publisher` | `uris`: HTTP/HTTPS seeds at depth 0; normally a job |
| `rss_feed_publisher` | `uris`: RSS/Atom feeds; optional `max_concurrency` (default 8); emits article requests at depth 1; normally a job |
| `http_fetcher` | Resource reference `object_store`; global HTTP settings control retries and policy |
| `composite_extractor` | `object_store`, `enabled` extractor names; optional `timeout` (default `30s` per dependency stage) and `transformer_queue` output reference, defaulting to that resource name if present |
| `dfs_basic_accumulator` | `url_store` map, `max_depth`; optional `visited_urls` Bloom resource. Same-domain children return to its outbox; external domains are persisted. Omit the approximate filter with an exact crawl queue. |
| `dfs_basic_publisher` | `output_queue`, `url_store_path`, `visited_hostmap`, `rotate_after`; normally a job. Publishes one stored domain after the request queue remains empty long enough. |
| `news_accumulator` | `news_queue`; optional `seen_urls`, `max_depth` (default 1). Publishes article analyses and filters discovered links with news heuristics. |
| `transformer` | `enabled` values `composite` and/or `metric`; `search_addresses`. Indexes accepted messages synchronously. |
| `jsonl_sink` | `path`. Appends message envelopes and synchronizes writes. No outbox. |

Publishing workers require an outbox. `dfs_basic_publisher` publishes directly to its `output_queue`; transformers and sinks terminate their message path.

## Extractors

| Name | Required enabled extractors | Output |
| --- | --- | --- |
| `url` | None | Resolved HTTP/HTTPS links |
| `text` | None | Tag-stripped text with normalized whitespace |
| `title` | None | HTML title |
| `language` | `text` | ISO language name and confidence |
| `country` | `text` | Country codes from configured mention patterns |
| `company_name` | `text` | Company identifiers from configured names |
| `ngram` | `text` | Lowercased trigrams |
| `adversarial` | `url` | Enumeration and subdomain-explosion indicators |
| `sentiment` | `language`, `title` | English title sentiment |

Dependencies must be listed explicitly. Unknown, duplicate, missing, or cyclic dependencies fail validation.

### Retired services

Dashboard CRUD and streaming subscriptions are removed. Configure Elasticsearch indexing through transformer workers. Workspace execution limits are configured once through `/workspace/settings`; per-crawl policies retain local concurrency, pacing, retry, admission, and metric controls.

## Repeated pages

Guided crawls default to reversible repeated-page deprioritization. Custom
frontier resources opt in with `repeated_pages`; omission keeps the policy off.
The editor exposes thresholds, observation windows, bounds, admission share,
family exemptions, and stored-result analysis. See [Repeated pages](repeated-pages.md)
for defaults, migration, and graph folding.

### Text and n-gram retention

`retain_text_content` is a crawl-level boolean, default `false`. Guided definitions
and the root `config` object in custom pipelines use the same setting. **Retain
text content and n-grams** is available in both editors and compiled previews.
Enabling it permits configured text/ngram outputs; it does not add extractors.

Configured text-dependent extraction runs before the persistence filter. With
retention disabled, records omit body text, excerpts and plaintext n-grams.
Titles, URLs, derived extraction results, structural observations and bounded
hashed similarity fingerprints remain. Versioned `analysis_evidence` records
current protection assessments and repeated-page profiles with their coverage
and compatibility settings. Both live processing and historical analysis use
those observations. Changed protection rules or incompatible profile algorithms
cannot retrospectively inspect discarded text; coverage is reported unavailable.

Turning retention off changes subsequent writes and replayed deliveries. It does
not edit existing saved records. The separate, non-destructive **Prepare text
removal** operation compares every saved observation against evidence replay and
records resumable comparison receipts. Source changes, policy changes, comparison
failures and unsupported formats prevent a matching removal certificate.

Custom workers and resources must declare `application.ContentMetadataOnly` when
retention is disabled. Custom extractors declare `extractors.ContentMetadataOnly`
or `extractors.ContentBodyOutput`; declared body outputs are removed with built-in
text and n-grams after dependent extraction. A body-output extractor's registered
name must match its output name. These declarations extend the existing registry;
undeclared implementations are rejected during preparation.

Workspace registry format 3 prevents earlier binaries from silently reopening a
workspace with the new retention semantics. Migration preserves historical
configuration snapshots and a private copy of the previous registry.

Custom workers/resources that require historical plaintext declare
`application.ContentRequiresPlaintext`; preparation rejects them when retention
is off. A `ContentMetadataOnly` participant must operate on stripped analysis
records and persist metadata only. Extractor body-output declarations are saved
with evidence so removing an extractor from a later pipeline cannot hide its
previously declared plaintext output.

The **Storage maintenance** controls separate preparation from **Remove text and
n-grams**. Preparation streams saved records and durable queue receipts, compares
full-text/evidence observations, and records completion only after every source
has been checked. Detector-state replay is covered by controlled regression tests;
preparation does not rebuild the entire production detector database. It never
removes retained outputs. Removal requires the preparation ID, confirmation,
and verified inventory of project recovery copies. Incomplete copy proofs,
changed sources, incompatible settings, and unsupported formats stop removal.
Removal checks every record against its comparison receipt before rewriting and
verifies the rewritten records. Existing completed full-state replay certificates
remain supported; record-parity completion does not claim a full-state replay.
Plain histories remain plain; segmented histories retain their format. Records
keep their delivery identities when source generations and offsets change.

Offline copies use the existing maintenance binary:

```sh
go build -o build/delver-maintenance ./cmd/delver-maintenance
./build/delver-maintenance -mode prepare-text-copy -copy /absolute/project/backup.tar \
  -format tar -retention-spec /private/copy-spec.json -evidence /private/comparison.sqlite
./build/delver-maintenance -mode remove-text-copy -apply -copy /absolute/project/backup.tar \
  -format tar -retention-spec /private/copy-spec.json -evidence /private/comparison.sqlite \
  -preparation /private/prepared-copy.json -gate /private/complete-comparison-gate.json
```

The spec captures the crawl/run, original owning source path, configuration and
rule digests, exact rules, repeated-page settings, and declared body outputs. The
gate contains the matching completed run comparison and all copy preparations.
Metadata-only copies are inspected without rewriting them. Unknown members or
ownership prevent verification. Generated specs, proofs and comparison databases
are private runtime evidence, not repository files.

Text-retention preparation does not suppress restricted-content enforcement. A detected indicator still invokes the configured quarantine and purge; changed sources require a new preparation.

Offline frontier copies are checked using their current logical snapshot.
Copies with obsolete indexed versions require a verified compact replacement
before cleanup is certified. Compaction uses the same key/value/TTL digest check
as queue maintenance and runs only after the complete deletion gate. Unreadable
current values and unknown namespaces prevent verification.

Stored-content reassessment blocks detected sites immediately and captures each
incident’s own purge targets before deleting graph data. Physical cleanup waits
for the assessment read phase, then processes waiting restricted-content targets
in a shared pass. Incidents retain separate rules and target sets. Retrying a
failed shared pass also retries its failed members; completed incidents are not
reopened. Cancellation and restart preserve pending cleanup.
