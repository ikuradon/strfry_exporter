package collector

import (
	"context"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ikuradon/strfry_exporter/internal/lmdbfile"
)

// ReaderTracker turns snapshots of the reader table into "how long has the
// oldest reader been stuck".
//
// The reader table has no timestamps. A slot is identified by (slot, pid,
// tid, txnid); the first time such a reader is seen behind the last
// committed transaction is remembered, and its age is measured from there.
// Readers at the latest transaction are not tracked: they do not hold back
// page reuse, and with no writes going on they would otherwise look old.
type ReaderTracker struct {
	now func() time.Time

	mu     sync.Mutex
	behind map[readerKey]time.Time
}

type readerKey struct {
	slot  int
	pid   uint32
	tid   uint64
	txnID uint64
}

// NewReaderTracker returns a tracker using now as its clock (time.Now if nil).
func NewReaderTracker(now func() time.Time) *ReaderTracker {
	if now == nil {
		now = time.Now
	}
	return &ReaderTracker{now: now, behind: map[readerKey]time.Time{}}
}

// Observe records a reader table snapshot and returns the age of the oldest
// reader that is behind the last committed transaction (0 if none).
func (t *ReaderTracker) Observe(rt lmdbfile.ReaderTable) time.Duration {
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()

	seen := make(map[readerKey]struct{}, len(rt.Readers))
	var oldest time.Duration
	for _, r := range rt.Readers {
		if !r.Active() || r.TxnID >= rt.TxnID {
			continue
		}
		k := readerKey{r.Slot, r.PID, r.TID, r.TxnID}
		seen[k] = struct{}{}
		since, ok := t.behind[k]
		if !ok {
			t.behind[k] = now
			continue
		}
		oldest = max(oldest, now.Sub(since))
	}
	for k := range t.behind {
		if _, ok := seen[k]; !ok {
			delete(t.behind, k)
		}
	}
	return oldest
}

// Config configures the LMDB collectors.
type Config struct {
	DBDir  string              // directory holding data.mdb and lock.mdb
	Layout lmdbfile.LockLayout // lock.mdb layout
	Now    func() time.Time    // clock; time.Now if nil
	Logger *slog.Logger        // collection errors are logged here; slog.Default() if nil
}

// Exporter is a prometheus.Collector for the file, meta and lock sources,
// and owns the background reader sampler.
type Exporter struct {
	sources []*state
	lock    *lockSource
	now     func() time.Time
	logger  *slog.Logger
}

// New builds the collector for cfg.
func New(cfg Config) *Exporter {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	data := filepath.Join(cfg.DBDir, "data.mdb")
	lock := newLockSource(filepath.Join(cfg.DBDir, "lock.mdb"), cfg.Layout, NewReaderTracker(cfg.Now))
	return &Exporter{
		sources: []*state{{src: newFileSource(data)}, {src: newMetaSource(data)}, {src: lock}},
		lock:    lock,
		now:     cfg.Now,
		logger:  cfg.Logger,
	}
}

// Describe implements prometheus.Collector.
func (e *Exporter) Describe(ch chan<- *prometheus.Desc) {
	for _, st := range e.sources {
		st.src.describe(ch)
	}
	ch <- successDesc
	ch <- durationDesc
	ch <- lastSuccessDesc
}

// Collect implements prometheus.Collector.
func (e *Exporter) Collect(ch chan<- prometheus.Metric) {
	for _, st := range e.sources {
		collectOne(st, e.now, e.onError, ch)
	}
}

func (e *Exporter) onError(collector string, err error) {
	e.logger.Warn("collection failed", "collector", collector, "err", err)
}

// SampleReaders reads the reader table every interval until ctx is done, so
// that reader ages are tracked between scrapes. Errors are left for the
// scrape to report.
func (e *Exporter) SampleReaders(ctx context.Context, interval time.Duration) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		if rt, err := lmdbfile.ReadReaderTableFile(e.lock.path, e.lock.layout); err == nil {
			e.lock.tracker.Observe(rt)
		} else {
			e.logger.Debug("reader sample failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
