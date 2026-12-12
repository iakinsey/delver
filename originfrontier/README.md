# Resident origin frontier

`PagedQueue` implements Delver's existing worker queue contracts. `SpineStore`
owns durable Pebble records; resident shard owners schedule bounded origin heads.
SQLite remains the report read model. The production registration is
`crawler.RegisterNative`.

The default layout has 4,096 virtual buckets and four physical shards. Canonical
sites select bucket ownership; HTTP origins retain separate pacing and readiness.
The configured request-cache budget is shared across physical shards. Selection
reads active origin heads rather than traversing retained URL history.

Breadth-first, depth-first, host-diverse and adaptive traversal retain their
ordering within runnable priority classes. Retries, repeated-page admission
shares, capacity borrowing, finite retention, rediscovery and periodic revisits
use the same durable owner state. Request, delivery, source and publication
identities survive reopening.

## Publication and maintenance

Discoveries enter a source-owned durable outbox before bounded handoff to their
destination owners. Routing, report projection and retirement have separate
continuations and debt measurements. A receiving report transaction commits its
rows and source watermark together. Retiring those acknowledged report inputs
may be repeated after a crash; it does not require another synchronous commit.
Work, delivery acknowledgments and protection cleanup remain synchronous.

Report projection combines already available work in bounded transactions;
there is no batching timer. Batches retain independent receipts and are limited
by work, metadata-row and byte budgets. Separate shard owners can commit
independently.

## Protection and recovery

Workers retain URL checks, response inspection, cancellation and final write
fences. Purging covers native pages, receipts, retries, detector metadata,
projection inputs and derived caches. Nonzero restricted-content purge depth
uses committed raw graph edges, independently of family folding. Those edges
must be ready before live startup admits work.

Closed-run cleanup binds its existing report ledger without first publishing
blocked outbox records. Its resource cannot start request execution. Live
startup retains the graph barrier.

Owner-controlled migration and reverse projection use bounded, resumable
workspace operations. Retired native evidence is registered as an inactive
managed archive so later protection cleanup can still find it. Registry and
storage versions fence incompatible binaries. A backend reversal does not by
itself authorize an older executable to open a newer registry.

For maintenance before runtime startup, stop the normal service and run:

```sh
go build -o build/workspace-maintenance ./examples/workspace-maintenance
./build/workspace-maintenance -workspace /path/to/run-data/workspace
```

This opens the existing workspace API on `127.0.0.1:8081` without starting
crawl runtimes or background cleanup. Saved run intent is unchanged. Use the
serialized migration or restoration operations after the selected run has
settled; close the maintenance process before starting the normal service.
Both modes require exclusive workspace ownership.

Optional receipt snapshots accelerate historical lookups. They are rebuildable;
ownership, policy, generation and checksum checks govern their use. Missing,
stale or corrupt acceleration falls back to authoritative records. Mutable
snapshot files must never be shared between experimental working copies.

## Validation tools

From the repository root:

```sh
go -C originfrontier test ./... -count=1
go -C originfrontier test -race ./... -count=1
go -C originfrontier vet ./...
make test-native-million-disk DISK_ROOT=/path/to/private/test-storage
```

Tests and benchmarks are individually selectable with the normal Go runner.
The root `make test`, `make test-race` and `make test-static` targets include both
this module and `frontiercodec`. `make test-frontierlab` remains an alias for the
codec suite.
Captured-data commands require private, verified fixture paths; their artifacts
belong outside Git. `cmd/prepare-native-fixture` uses supported engine checkpoints
and ordinary owner locks. `cmd/frontiernext-app` and the alternative ledgers are
standalone diagnostic tools. They are not registered by the production entry
point; default-binary symbol checks cover that separation.

The captured cold-history benchmarks accept resolved shard paths below
`/var/lib/delver-experiments/` or the current user's cache directory under
`delver-validation/`. They reject the root itself, sibling directories, path
traversal and unresolved symlinks. These checks do not authorize opening a live
database; captures must be closed and owned by the measurement process.

Runtime comparisons must record the binary, configuration, workload, storage,
resource budgets, successful/unique HTML throughput, stage distributions,
maintenance debt and unchanged controls. RAM-backed diagnostics are not evidence
of persistent-storage performance or power-loss durability.

Primary storage compacts automatically. Existing value-log controls govern the
retained legacy handoff database, not Pebble compaction. Native storage audits
export format-2 primary namespace counts and checksums through the owning
resource; they do not expose values or claim unavailable version statistics.
