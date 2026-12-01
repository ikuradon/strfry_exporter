package collector

import (
	"fmt"
	"os"
	"syscall"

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
			"Pages of LMDB's free-list tree by page type. A proxy for the amount of free space inside data.mdb.", "type"),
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

// lockSource: the reader table of lock.mdb.
type lockSource struct {
	path    string
	layout  lmdbfile.LockLayout
	tracker *ReaderTracker

	max, used, active, lag, age *prometheus.Desc
}

func newLockSource(path string, layout lmdbfile.LockLayout, tracker *ReaderTracker) *lockSource {
	return &lockSource{
		path:    path,
		layout:  layout,
		tracker: tracker,
		max:     desc("readers_max", "Reader slots in lock.mdb (maxreaders)."),
		used:    desc("reader_slots_used", "Reader slots ever claimed since lock.mdb was initialised (high-water mark)."),
		active:  desc("readers_active", "Reader slots currently holding a read snapshot."),
		lag: desc("oldest_reader_txn_lag",
			"Write transactions committed since the snapshot of the oldest active reader. "+
				"Pages freed after that snapshot cannot be reused, so a large lag grows data.mdb."),
		age: desc("oldest_reader_age_seconds",
			"How long the oldest active reader has been seen behind the last committed transaction, "+
				"at the resolution of the reader sampling interval (0 if none)."),
	}
}

func (s *lockSource) name() string { return "lock" }

func (s *lockSource) describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{s.max, s.used, s.active, s.lag, s.age} {
		ch <- d
	}
}

func (s *lockSource) collect() ([]prometheus.Metric, error) {
	t, err := lmdbfile.ReadReaderTableFile(s.path, s.layout)
	if err != nil {
		return nil, err
	}
	age := s.tracker.Observe(t)
	return []prometheus.Metric{
		gauge(s.max, float64(t.MaxReaders)),
		gauge(s.used, float64(t.NumReaders)),
		gauge(s.active, float64(t.ActiveCount())),
		gauge(s.lag, float64(t.OldestLag())),
		gauge(s.age, age.Seconds()),
	}, nil
}
