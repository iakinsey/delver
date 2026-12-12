# Analysis completion receipts

The native processing worker records a versioned completion receipt only after
extraction, discovery/reporting, and its configured result sink return success.
The receipt commits synchronously before the input acknowledgment permits
removal of the temporary response object. It contains destination metadata and
hashes, never body text, n-grams, headers, or feature values.

The identity hashes the complete fetched-response metadata and logical message
ID, plus the configured processing contract. Lease IDs and queue retry counters
are excluded. A revisit, changed response, or changed processing contract does
not reuse the proof. Pre-extracted inputs also include their analysis features
in the hash. Change the contract version when changing analysis semantics.

A replay with a matching durable receipt skips analysis and sink writes. A
missing object without a matching receipt remains a failure; no automatic
refetch or blind acknowledgment occurs. Custom resources without the optional
receipt capability retain their existing at-least-once behavior. Failures after
a sink commit but before the receipt commit can still repeat a sink write.

Receipts share native evidence storage and canonical-site ownership. They
participate in purge, shard movement, migration and reverse projection. Format
30 prevents older native readers from silently ignoring these obligations.
Finite deduplication retention expires proof through bounded maintenance;
expired proof becomes unknown rather than authorizing a dropped delivery.
Permanent retention keeps the receipts.

Historical report rows prove only report persistence, not completion of all
sinks. Do not retire historical failed deliveries on that evidence alone.
Completion receipts are not backfilled from report rows.

Run the focused regressions and serial durable-overhead comparison with:

```sh
go test ./types/message ./protection ./frontier -run 'Test(AnalysisCompletion|FailureCause|NativeEvidenceRestoreAndPurge)'
go -C originfrontier test . ./crawler -run 'Test(AnalysisCompletion|NativeRetryAndTerminal)'
go -C originfrontier test ./crawler -run '^$' -bench '^BenchmarkAnalysisCompletionPipeline' -benchtime=3000x
```

Use a persistent-disk `TMPDIR` for the benchmark. Compare baseline and receipt
subtests in alternating order; they use the same synthetic extraction, native
discovery, synchronous JSONL sink, SQLite report projection and object lifecycle. Report
projection is drained every 32 inputs and at completion. This measures processing
cost, not network throughput. The completion receipt introduces a synchronous
storage boundary; its overhead must be included in deployment decisions.
