# strfry_exporter

Prometheus exporter for the LMDB database of a [strfry](https://github.com/hoytech/strfry) relay.

It reads only the two meta pages of `data.mdb` and the reader table of `lock.mdb`
(a few KiB per scrape) from a **read-only** mount. It does not link liblmdb, take a
reader slot, lock anything, or share a PID/network namespace with strfry, so it keeps
running across relay restarts and cannot make the database grow.

Traffic, write and connection counters are not duplicated here: scrape strfry's own
`/metrics` (port 7777) directly. See `deploy/` for the Prometheus and compose changes
and `docs/design-v2.md` for the design.

## Metrics

| Metric | Type | Meaning |
|---|---|---|
| `strfry_lmdb_file_size_bytes` | gauge | `st_size` of data.mdb |
| `strfry_lmdb_file_allocated_bytes` | gauge | `st_blocks*512` of data.mdb |
| `strfry_lmdb_map_size_bytes` | gauge | configured map size |
| `strfry_lmdb_page_size_bytes` | gauge | page size |
| `strfry_lmdb_used_bytes` | gauge | `(last page + 1) * page size` (includes free pages) |
| `strfry_lmdb_write_txns_total` | counter | last committed txn ID = write txns by every writer (relay, router, cron) |
| `strfry_lmdb_freelist_entries` | gauge | entries of the free-list tree |
| `strfry_lmdb_freelist_pages{type}` | gauge | branch/leaf/overflow pages of the free-list tree (proxy for free space) |
| `strfry_lmdb_freelist_depth` | gauge | depth of the free-list tree |
| `strfry_lmdb_readers_max` | gauge | reader slots in lock.mdb |
| `strfry_lmdb_reader_slots_used` | gauge | reader slots ever claimed (high-water mark) |
| `strfry_lmdb_readers_active` | gauge | slots holding a snapshot now |
| `strfry_lmdb_oldest_reader_txn_lag` | gauge | txns committed since the oldest active snapshot |
| `strfry_lmdb_oldest_reader_age_seconds` | gauge | how long the oldest snapshot has been seen behind (sampled every `-reader-sample-interval`) |
| `strfry_exporter_collect_success{collector}` | gauge | 1/0 per collector (`file`, `meta`, `lock`); on failure that collector's metrics are omitted |
| `strfry_exporter_collect_duration_seconds{collector}` | gauge | duration of the last collection |
| `strfry_exporter_last_success_timestamp_seconds{collector}` | gauge | last successful collection |
| `strfry_exporter_build_info{version,revision,goversion}` | gauge | always 1 |

Plus the standard `go_*` and `process_*` metrics.

## Flags

```
-db-dir string                 directory with data.mdb and lock.mdb (default "/strfry-db")
-listen string                 address to serve /metrics on (default ":9777")
-reader-sample-interval dur    reader table sampling interval (default 5s)
-lock-format uint              expected lock.mdb format word (default 0x10001)
-log-level level               debug, info, warn, error (default info)
-healthcheck                   probe /healthz on the -listen port and exit (container healthcheck)
-version                       print the version
```

Supported: liblmdb 0.9.x on amd64 and arm64 (lock layout), data format version 1.

## Development

```sh
just test       # go test -race ./...
just lint       # gofmt, go vet, staticcheck
just image      # docker build -t local/strfry-exporter:v2
just fixtures   # regenerate testdata with Debian bookworm's liblmdb0 (needs docker)
```

The fixtures in `internal/lmdbfile/testdata` are real LMDB files written by liblmdb
0.9.24 (the version in strfry's production image), with the values liblmdb itself
reports (`mdb_stat -ef`, `env.info()`, `env.readers()`) in `expected.json`.
