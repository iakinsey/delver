# Frontier evidence codecs

This module supplies the resident frontier's versioned evidence records and
bounded analysis transitions. Its reader and mutation types separate structural,
repeated-page, trap and gateway processing from authoritative shard commits.
Stored fingerprints and measurements support analysis without additional page
bodies or plaintext n-gram indexes.

The resident scheduler, ownership fences and Pebble persistence live in
`../originfrontier`. Delver's production entry point registers that backend.
This module's older storage adapters and comparison programs remain runnable
fixtures; they are not production registrations. Their constructors are absent
from the default binary.

Legacy readers, imports and reverse-projection helpers preserve available
observations, source identities, classifications and exemptions. Unsupported
versions or incomplete coverage produce explicit errors or unavailable states.
Protection cleanup handles observations, family frames, member references,
routing metadata and replay records.

Run the module's regression tests from the repository root:

```sh
go -C frontiercodec test ./... -count=1
go -C frontiercodec test -race ./... -count=1
```

Benchmarks are individually selectable with `go test -bench`. Captured records,
measurements, profiles and generated reports remain private and outside Git.
