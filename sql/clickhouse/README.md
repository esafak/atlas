# Atlas ClickHouse Driver (OSS)

This package implements an OSS-only Atlas driver for ClickHouse.

## Supported versions

- Minimum supported: ClickHouse 26.3 LTS.
- Latest verified: ClickHouse 26.12 (any patch release).
- Latest 3 stable releases and the current LTS line follow ClickHouse's own support policy.

The server version is detected with `SELECT version()` on connect. Versions
older than 26.3 are rejected. Versions newer than the latest verified release
require an explicit pin:

```
clickhouse://user:pass@host:9000/database?server_version=26.8
```

`server_version` accepts `YY.M` or a full version in the verified range and
caps the capability level to `min(detected, pinned)`. If the server version is
unparseable and a valid pin is supplied, the pinned version is used.

## Capability gating

`internal/chversion` parses ClickHouse's `YY.M.patch.build` CalVer scheme and
hosts a doc-cited capability registry. Capabilities are added only for code
paths that actually differ inside the supported range; runtime probes
(`system.settings`, `system.functions`, `system.table_engines`,
`system.data_type_families`) are cached per connection when version alone is
not sufficient.

## OSS-only scope

Excluded in v1:

- ClickHouse Cloud-only engines/features (`Shared*` engines, Cloud-only settings).
- Experimental features (`allow_experimental_*` / preview features).
- External table engines (Kafka, S3, MySQL, PostgreSQL, URL, File, ...) and
  `Distributed`.
- Dictionary sources other than ClickHouse table sources.
- Cross-cluster DDL (`ON CLUSTER`).

Unsupported objects found during inspection are preserved as opaque objects;
any diff that adds, modifies, or drops one returns an error instead of
generating destructive DDL.

## In-place changes

ClickHouse cannot modify table engine, `ORDER BY`, `PARTITION BY`,
`PRIMARY KEY`, or `SAMPLE BY` in place. Such diffs return an error; write an
explicit recreate migration instead. Plans are always non-transactional
(`Transactional: false`) because ClickHouse has no multi-statement DDL
transactions. The driver registers a `TxOpener` error and `atlas migrate apply`
defaults to `--tx-mode=none` for ClickHouse; explicit `--tx-mode=file` or `all`
fails with an actionable error.

`ALTER TABLE` mutations (column modifications and index/projection
materialization) run asynchronously; apply returns after the statements are
accepted, not after mutations complete.

## Revisions and locks

Migration revisions are stored in an insert-only MergeTree table
(`atlas_schema_revisions`) and read by selecting the latest row per version.
`DeleteRevision` appends a tombstone row. This avoids ClickHouse's asynchronous
`ALTER UPDATE` and unsupported `ON CONFLICT` upserts.

ClickHouse has no advisory/named locks; `Driver.Lock` is a no-op and concurrent
migration runs are not protected in v1.
