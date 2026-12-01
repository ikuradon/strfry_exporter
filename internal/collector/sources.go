package collector

import (
	"fmt"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ikuradon/strfry_exporter/internal/lmdbfile"
)

func desc(name, help string, labels ...string) *prometheus.Desc {
	return prometheus.NewDesc(prometheus.BuildFQName(namespace, "lmdb", name), help, labels, nil)
}

func gauge(d *prometheus.Desc, v float64, labels ...string) prometheus.Metric {
	return prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, labels...)
}

// fileSource: stat(2) of data.mdb.
type fileSource struct {
	path string

	size, allocated *prometheus.Desc
}

func newFileSource(path string) *fileSource {
	return &fileSource{
		path:      path,
		size:      desc("file_size_bytes", "Size of data.mdb (st_size). LMDB files never shrink without a compaction."),
		allocated: desc("file_allocated_bytes", "Disk space allocated to data.mdb (st_blocks*512)."),
	}
}

func (s *fileSource) name() string { return "file" }

func (s *fileSource) describe(ch chan<- *prometheus.Desc) {
	ch <- s.size
	ch <- s.allocated
}

func (s *fileSource) collect() ([]prometheus.Metric, error) {
	fi, err := os.Stat(s.path)
	if err != nil {
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, fmt.Errorf("stat %s: no block count on this platform", s.path)
	}
	return []prometheus.Metric{
		gauge(s.size, float64(fi.Size())),
		gauge(s.allocated, float64(st.Blocks)*512),
	}, nil
}

// metaSource: the newest meta page of data.mdb.
type metaSource struct {
	path string

	mu         sync.Mutex
	lastTxn    uint64 // last transaction ID served
	pendingTxn uint64 // a lower ID seen once, accepted if seen again

	mapSize, pageSize, used, txns, freeEntries, freePages, freeDepth *prometheus.Desc
}

func newMetaSource(path string) *metaSource {
	return &metaSource{
		path:     path,
		mapSize:  desc("map_size_bytes", "Configured LMDB map size (upper bound of the database size)."),
		pageSize: desc("page_size_bytes", "LMDB page size."),
		used:     desc("used_bytes", "Used part of the map, (last page number + 1) * page size. Includes free pages."),
		txns: desc("write_txns_total",
			"ID of the last committed LMDB write transaction, i.e. write transactions since the database was created, "+
				"by every writer (relay, router, cron). Restarts from a low value only after a compaction."),
		freeEntries: desc("freelist_entries", "Entries in LMDB's free-list tree (one per transaction that freed pages)."),
		freePages: desc("freelist_pages",
			"Pages making up LMDB's free-list tree itself, by page type. This is NOT the number of free pages "+
				"and cannot be converted to free bytes; use it only as a trend of free-list growth.", "type"),
		freeDepth: desc("freelist_depth", "Depth of LMDB's free-list tree."),
	}
}

func (s *metaSource) name() string { return "meta" }

func (s *metaSource) describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{s.mapSize, s.pageSize, s.used, s.txns, s.freeEntries, s.freePages, s.freeDepth} {
		ch <- d
	}
}

func (s *metaSource) collect() ([]prometheus.Metric, error) {
	m, err := lmdbfile.ReadMetaFile(s.path)
	if err != nil {
		return nil, err
	}
	if err := s.checkMonotonic(m.TxnID); err != nil {
		return nil, err
	}
	return []prometheus.Metric{
		gauge(s.mapSize, float64(m.MapSize)),
		gauge(s.pageSize, float64(m.PageSize)),
		gauge(s.used, float64(m.UsedBytes())),
		prometheus.MustNewConstMetric(s.txns, prometheus.CounterValue, float64(m.TxnID)),
		gauge(s.freeEntries, float64(m.Free.Entries)),
		gauge(s.freePages, float64(m.Free.BranchPages), "branch"),
		gauge(s.freePages, float64(m.Free.LeafPages), "leaf"),
		gauge(s.freePages, float64(m.Free.OverflowPages), "overflow"),
		gauge(s.freeDepth, float64(m.Free.Depth)),
	}, nil
}

// checkMonotonic keeps strfry_lmdb_write_txns_total from going backwards
// on a bad read. A lower transaction ID is only accepted when the next read
// returns it again (a compaction really did reset it).
func (s *metaSource) checkMonotonic(txn uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if txn < s.lastTxn && txn != s.pendingTxn {
		s.pendingTxn = txn
		return fmt.Errorf("transaction ID went back from %d to %d; not served until read again", s.lastTxn, txn)
	}
	s.lastTxn, s.pendingTxn = txn, 0
	return nil
}

// lockSource: the reader table of lock.mdb.
//
// Every slot is taken at face value: liveness of the PIDs (in strfry's PID
// namespace, not ours) is not checked and nothing is cleaned up. A slot of a
// dead process keeps pinning its snapshot until liblmdb clears it, so it is
// counted like a live one.
type lockSource struct {
	path    string
	layout  lmdbfile.LockLayout
	tracker *ReaderTracker

	// mu serialises read+Observe between scrapes and the background
	// sampler, so the tracker never sees an older table after a newer one.
	mu sync.Mutex

	max, highWater, claimed, pinning, lag, age *prometheus.Desc
}

func newLockSource(path string, layout lmdbfile.LockLayout, tracker *ReaderTracker) *lockSource {
	return &lockSource{
		path:    path,
		layout:  layout,
		tracker: tracker,
		max:     desc("readers_max", "Reader slots in lock.mdb (maxreaders)."),
		highWater: desc("reader_slots_high_water",
			"Highest number of reader slots ever claimed since lock.mdb was initialised (mti_numreaders). Not current use."),
		claimed: desc("reader_slots_claimed",
			"Reader slots currently claimed in the table (PID set). Use this over readers_max for slot occupancy. "+
				"Includes slots of dead processes until liblmdb clears them."),
		pinning: desc("reader_slots_pinning",
			"Reader slots in the table that pin a snapshot (PID and transaction ID set): candidates that block page reuse. "+
				"Process liveness is not checked."),
		lag: desc("oldest_reader_txn_lag",
			"Write transactions committed since the oldest snapshot pinned in the reader table. "+
				"Pages freed after that snapshot cannot be reused, so a large lag grows data.mdb."),
		age: desc("oldest_reader_age_seconds",
			"Longest time any slot has been observed pinning the same snapshot behind the last committed transaction, "+
				"measured from the first sample that saw it behind (sampling interval resolution; 0 if none)."),
	}
}

func (s *lockSource) name() string { return "lock" }

func (s *lockSource) describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{s.max, s.highWater, s.claimed, s.pinning, s.lag, s.age} {
		ch <- d
	}
}

// sample reads the reader table and feeds the tracker, under s.mu.
func (s *lockSource) sample() (lmdbfile.ReaderTable, time.Duration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, err := lmdbfile.ReadReaderTableFile(s.path, s.layout)
	if err != nil {
		return t, 0, err
	}
	return t, s.tracker.Observe(t), nil
}

func (s *lockSource) collect() ([]prometheus.Metric, error) {
	t, age, err := s.sample()
	if err != nil {
		return nil, err
	}
	return []prometheus.Metric{
		gauge(s.max, float64(t.MaxReaders)),
		gauge(s.highWater, float64(t.NumReaders)),
		gauge(s.claimed, float64(t.Claimed())),
		gauge(s.pinning, float64(t.ActiveCount())),
		gauge(s.lag, float64(t.OldestLag())),
		gauge(s.age, age.Seconds()),
	}, nil
}
