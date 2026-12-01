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
| `strfry_lmdb_write_txns_total` | counter | last committed txn ID = write txns by every writer (relay, router, cron); after data.mdb is replaced (new device/inode, e.g. compaction) the new value is served at once; on the same file a lower value is only served after 3 consecutive lower reads |
| `strfry_lmdb_freelist_entries` | gauge | entries of the free-list tree |
| `strfry_lmdb_freelist_pages{type}` | gauge | branch/leaf/overflow pages of the free-list tree **itself**; not the number of free pages, not convertible to bytes; a trend only |
| `strfry_lmdb_freelist_depth` | gauge | depth of the free-list tree |
| `strfry_lmdb_readers_max` | gauge | reader slots in lock.mdb |
| `strfry_lmdb_reader_slots_high_water` | gauge | most slots ever claimed since lock.mdb was initialised (`mti_numreaders`); not current use |
| `strfry_lmdb_reader_slots_claimed` | gauge | slots claimed now (PID set): current occupancy, compare with `readers_max` |
| `strfry_lmdb_reader_slots_pinning` | gauge | slots pinning a snapshot (PID and txnid set). PIDs are not checked for liveness; a dead process's slot counts until liblmdb clears it |
| `strfry_lmdb_oldest_reader_txn_lag` | gauge | txns committed since the oldest pinned snapshot |
| `strfry_lmdb_oldest_reader_age_seconds` | gauge | longest time a slot has been observed pinning the same snapshot behind the last txn (from the first sample that saw it behind; `-reader-sample-interval` resolution) |
| `strfry_exporter_collect_success{collector}` | gauge | 1/0 per collector (`file`, `meta`, `lock`); on failure that collector's metrics are omitted, so alert on this for missing data |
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
-lock-mutex-kind uint          expected glibc __kind of lock.mdb's mutexes (default 0x90; 0 disables)
-log-level level               debug, info, warn, error (default info)
-healthcheck                   probe /healthz on the -listen port and exit (container healthcheck)
-version                       print the version
```

## Assumptions (LMDB ABI)

strfry must be built against **glibc** liblmdb 0.9.x, as strfry's `custom.Dockerfile`
does (Debian bookworm, liblmdb0 0.9.24). In yabu.me production the relay runs such a
build (strfry 1.1.2-148, to be replaced by the 1.1.3 tag built the same way); the
official Alpine (musl) images are not used.

- `data.mdb`: data format version 1, 64-bit little-endian. Libc-independent.
- `lock.mdb`: amd64 layout (glibc `pthread_mutex_t` of 40 bytes: txnid at 48,
  `mti_numreaders` at 56, reader slots of 64 bytes from 128) or arm64 (48-byte mutex:
  56/64/192); `mtb_format` 0x10001; both mutexes with glibc `__kind` 0x90 (robust,
  process-shared); zero padding in the header and the slots.

These properties (format word, mutex `__kind`, padding, header/slot consistency) are
checked on every read. A mismatch that the checks detect turns into missing data:
`strfry_exporter_collect_success{collector="lock"}` goes to 0 and no lock metrics are
served. The checks cannot tell every ABI difference apart, though: a different build
that happens to pass them all could be misread. Keep strfry built as above, and revisit
these assumptions before changing how it is built.

## Consistency

The files are read while strfry writes them, without locks:

- Meta pages: both are read until two consecutive reads are identical (at most 5),
  and both must be valid, as `mdb_env_read_header` requires. Any I/O error fails the
  collection; there is no fallback to one page.
- Reader table: the whole file is read, then the header again; the table is used only
  if the slot count is unchanged, the txn ID did not go back, and no slot is newer
  than the header (at most 5 reads). Scrapes and the background sampler take turns.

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
