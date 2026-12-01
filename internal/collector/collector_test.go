package collector

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ikuradon/strfry_exporter/internal/lmdbfile"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func copyFixture(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	for _, f := range []string{"data.mdb", "lock.mdb"} {
		b, err := os.ReadFile(filepath.Join("..", "lmdbfile", "testdata", name, f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, f), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func newRegistry(t *testing.T, dir string, clock *fakeClock) (*prometheus.Registry, *Exporter) {
	t.Helper()
	layout, err := lmdbfile.LayoutFor("amd64")
	if err != nil {
		t.Fatal(err)
	}
	e := New(Config{
		DBDir:  dir,
		Layout: layout,
		Now:    clock.now,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	reg := prometheus.NewPedanticRegistry()
	if err := reg.Register(e); err != nil {
		t.Fatal(err)
	}
	return reg, e
}

var lmdbMetrics = []string{
	"strfry_lmdb_file_size_bytes",
	"strfry_lmdb_map_size_bytes",
	"strfry_lmdb_page_size_bytes",
	"strfry_lmdb_used_bytes",
	"strfry_lmdb_write_txns_total",
	"strfry_lmdb_freelist_entries",
	"strfry_lmdb_freelist_pages",
	"strfry_lmdb_freelist_depth",
	"strfry_lmdb_readers_max",
	"strfry_lmdb_reader_slots_used",
	"strfry_lmdb_readers_active",
	"strfry_lmdb_oldest_reader_txn_lag",
	"strfry_lmdb_oldest_reader_age_seconds",
	"strfry_exporter_collect_success",
}

func TestCollectFixture(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	reg, _ := newRegistry(t, copyFixture(t, "lagging"), clock)

	// Values from testdata/lagging/expected.json (liblmdb 0.9.24). data.mdb
	// is truncated to its two meta pages in the fixture, hence 8192.
	want := `
# HELP strfry_exporter_collect_success Whether the last collection of this collector succeeded (1) or failed (0).
# TYPE strfry_exporter_collect_success gauge
strfry_exporter_collect_success{collector="file"} 1
strfry_exporter_collect_success{collector="lock"} 1
strfry_exporter_collect_success{collector="meta"} 1
# HELP strfry_lmdb_file_size_bytes Size of data.mdb (st_size). LMDB files never shrink without a compaction.
# TYPE strfry_lmdb_file_size_bytes gauge
strfry_lmdb_file_size_bytes 8192
# HELP strfry_lmdb_freelist_depth Depth of LMDB's free-list tree.
# TYPE strfry_lmdb_freelist_depth gauge
strfry_lmdb_freelist_depth 1
# HELP strfry_lmdb_freelist_entries Entries in LMDB's free-list tree (one per transaction that freed pages).
# TYPE strfry_lmdb_freelist_entries gauge
strfry_lmdb_freelist_entries 7
# HELP strfry_lmdb_freelist_pages Pages of LMDB's free-list tree by page type. A proxy for the amount of free space inside data.mdb.
# TYPE strfry_lmdb_freelist_pages gauge
strfry_lmdb_freelist_pages{type="branch"} 0
strfry_lmdb_freelist_pages{type="leaf"} 1
strfry_lmdb_freelist_pages{type="overflow"} 0
# HELP strfry_lmdb_map_size_bytes Configured LMDB map size (upper bound of the database size).
# TYPE strfry_lmdb_map_size_bytes gauge
strfry_lmdb_map_size_bytes 6.7108864e+07
# HELP strfry_lmdb_oldest_reader_age_seconds How long the oldest active reader has been seen behind the last committed transaction, at the resolution of the reader sampling interval (0 if none).
# TYPE strfry_lmdb_oldest_reader_age_seconds gauge
strfry_lmdb_oldest_reader_age_seconds 0
# HELP strfry_lmdb_oldest_reader_txn_lag Write transactions committed since the snapshot of the oldest active reader. Pages freed after that snapshot cannot be reused, so a large lag grows data.mdb.
# TYPE strfry_lmdb_oldest_reader_txn_lag gauge
strfry_lmdb_oldest_reader_txn_lag 2
# HELP strfry_lmdb_page_size_bytes LMDB page size.
# TYPE strfry_lmdb_page_size_bytes gauge
strfry_lmdb_page_size_bytes 4096
# HELP strfry_lmdb_reader_slots_used Reader slots ever claimed since lock.mdb was initialised (high-water mark).
# TYPE strfry_lmdb_reader_slots_used gauge
strfry_lmdb_reader_slots_used 2
# HELP strfry_lmdb_readers_active Reader slots currently holding a read snapshot.
# TYPE strfry_lmdb_readers_active gauge
strfry_lmdb_readers_active 2
# HELP strfry_lmdb_readers_max Reader slots in lock.mdb (maxreaders).
# TYPE strfry_lmdb_readers_max gauge
strfry_lmdb_readers_max 126
# HELP strfry_lmdb_used_bytes Used part of the map, (last page number + 1) * page size. Includes free pages.
# TYPE strfry_lmdb_used_bytes gauge
strfry_lmdb_used_bytes 1.59744e+06
# HELP strfry_lmdb_write_txns_total ID of the last committed LMDB write transaction, i.e. write transactions since the database was created, by every writer (relay, router, cron). Restarts from a low value only after a compaction.
# TYPE strfry_lmdb_write_txns_total counter
strfry_lmdb_write_txns_total 35
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), lmdbMetrics...); err != nil {
		t.Fatal(err)
	}

	// The same reader still behind 30s later: its age shows.
	clock.t = clock.t.Add(30 * time.Second)
	want2 := `
# HELP strfry_lmdb_oldest_reader_age_seconds How long the oldest active reader has been seen behind the last committed transaction, at the resolution of the reader sampling interval (0 if none).
# TYPE strfry_lmdb_oldest_reader_age_seconds gauge
strfry_lmdb_oldest_reader_age_seconds 30
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want2), "strfry_lmdb_oldest_reader_age_seconds"); err != nil {
		t.Fatal(err)
	}
}

func TestLint(t *testing.T) {
	reg, _ := newRegistry(t, copyFixture(t, "idle"), &fakeClock{t: time.Unix(1, 0)})
	problems, err := testutil.GatherAndLint(reg)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Errorf("%s: %s", p.Metric, p.Text)
	}
}

func TestFailureDropsMetrics(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	dir := copyFixture(t, "idle")
	reg, _ := newRegistry(t, dir, clock)

	if n, err := testutil.GatherAndCount(reg, "strfry_lmdb_readers_max"); err != nil || n != 1 {
		t.Fatalf("before: %d %v", n, err)
	}

	// Corrupt lock.mdb: the lock collector fails, the others keep working,
	// and no stale reader metrics are served.
	if err := os.WriteFile(filepath.Join(dir, "lock.mdb"), make([]byte, 8192), 0o644); err != nil {
		t.Fatal(err)
	}
	clock.t = clock.t.Add(time.Minute)
	want := `
# HELP strfry_exporter_collect_success Whether the last collection of this collector succeeded (1) or failed (0).
# TYPE strfry_exporter_collect_success gauge
strfry_exporter_collect_success{collector="file"} 1
strfry_exporter_collect_success{collector="lock"} 0
strfry_exporter_collect_success{collector="meta"} 1
# HELP strfry_exporter_last_success_timestamp_seconds Unix time of the last successful collection of this collector (0 if never).
# TYPE strfry_exporter_last_success_timestamp_seconds gauge
strfry_exporter_last_success_timestamp_seconds{collector="file"} 1.80000006e+09
strfry_exporter_last_success_timestamp_seconds{collector="lock"} 1.8e+09
strfry_exporter_last_success_timestamp_seconds{collector="meta"} 1.80000006e+09
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want),
		"strfry_exporter_collect_success", "strfry_exporter_last_success_timestamp_seconds"); err != nil {
		t.Fatal(err)
	}
	if n, err := testutil.GatherAndCount(reg, "strfry_lmdb_readers_max", "strfry_lmdb_oldest_reader_txn_lag"); err != nil || n != 0 {
		t.Fatalf("stale lock metrics served: %d %v", n, err)
	}

	// Missing directory: everything fails, the exporter itself stays up.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if n, err := testutil.GatherAndCount(reg, "strfry_exporter_collect_success"); err != nil || n != 3 {
		t.Fatalf("after removal: %d %v", n, err)
	}
	if n, err := testutil.GatherAndCount(reg, lmdbMetrics[:len(lmdbMetrics)-1]...); err != nil || n != 0 {
		t.Fatalf("after removal, lmdb metrics: %d %v", n, err)
	}
}

func TestReaderTracker(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1000, 0)}
	tr := NewReaderTracker(clock.now)
	table := func(txn uint64, readers ...lmdbfile.Reader) lmdbfile.ReaderTable {
		return lmdbfile.ReaderTable{TxnID: txn, Readers: readers}
	}
	stuck := lmdbfile.Reader{Slot: 3, PID: 1, TID: 9, TxnID: 100}
	fresh := func(txn uint64) lmdbfile.Reader { return lmdbfile.Reader{Slot: 0, PID: 1, TID: 7, TxnID: txn} }
	idle := lmdbfile.Reader{Slot: 1, PID: 1, TID: 8, TxnID: lmdbfile.InvalidTxnID}

	steps := []struct {
		advance time.Duration
		table   lmdbfile.ReaderTable
		want    time.Duration
	}{
		{0, table(100, stuck, idle), 0},                       // at the latest txn: not behind
		{5 * time.Second, table(101, stuck, fresh(101)), 0},   // first seen behind
		{5 * time.Second, table(150, stuck, fresh(149)), 5e9}, // still the same snapshot
		{50 * time.Second, table(900, stuck, fresh(899)), 55e9},
		{5 * time.Second, table(905, fresh(904)), 0},                             // released
		{5 * time.Second, table(910, stuck, fresh(909)), 0},                      // same key again counts from scratch
		{0, table(910, lmdbfile.Reader{Slot: 3, PID: 2, TID: 9, TxnID: 100}), 0}, // other process
	}
	for i, s := range steps {
		clock.t = clock.t.Add(s.advance)
		if got := tr.Observe(s.table); got != s.want {
			t.Fatalf("step %d: got %v, want %v", i, got, s.want)
		}
	}
	if len(tr.behind) != 1 {
		t.Fatalf("tracker keeps %d keys, want 1", len(tr.behind))
	}
}
