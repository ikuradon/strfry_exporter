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

	mu       sync.Mutex
	haveLast bool   // false until a transaction ID has been served
	lastFile fileID // identity of data.mdb when lastTxn was read
	lastTxn  uint64 // last transaction ID served
	lowerRun int    // consecutive reads of the same file below lastTxn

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
	f, err := os.Open(s.path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	id, err := identify(f)
	if err != nil {
		return nil, err
	}
	m, err := lmdbfile.ReadMeta(f)
	if err != nil {
		return nil, err
	}
	if err := s.checkMonotonic(id, m.TxnID); err != nil {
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

// fileID identifies a file independently of its path: a compaction that
// moves a new data.mdb into place changes it.
type fileID struct{ dev, ino uint64 }

func identify(f *os.File) (fileID, error) {
	fi, err := f.Stat()
	if err != nil {
		return fileID{}, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, fmt.Errorf("stat %s: no inode on this platform", f.Name())
	}
	return fileID{dev: uint64(st.Dev), ino: st.Ino}, nil
}

// lowerReadsToAccept is how many consecutive reads of the same file must
// return a lower transaction ID before it is believed. On one file LMDB's
// transaction ID never decreases, so this only matters when a file is
// overwritten in place (same inode) by a different database.
const lowerReadsToAccept = 3

// checkMonotonic keeps strfry_lmdb_write_txns_total from going backwards on
// a bad read:
//
//   - the first value, and any value after data.mdb was replaced (new
//     device/inode, e.g. after a compaction), is accepted as is;
//   - on the same file, a lower value is refused until it has been read
//     lowerReadsToAccept times in a row (the values may differ: a live
//     database keeps committing).
func (s *metaSource) checkMonotonic(id fileID, txn uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.haveLast && id == s.lastFile && txn < s.lastTxn {
		s.lowerRun++
		if s.lowerRun < lowerReadsToAccept {
			return fmt.Errorf("transaction ID went back from %d to %d on the same file; not served until seen %d times in a row",
				s.lastTxn, txn, lowerReadsToAccept)
		}
	}
	s.haveLast, s.lastFile, s.lastTxn, s.lowerRun = true, id, txn, 0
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
