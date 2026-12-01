// Package collector exposes the state of a strfry LMDB environment as
// Prometheus metrics. All values are read from the files on every scrape
// (a few KiB of pread), so nothing stale is ever served: if a read fails,
// the collector's metrics are left out and strfry_exporter_collect_success
// drops to 0.
package collector

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const namespace = "strfry"

// source is one independently failing part of the exporter.
type source interface {
	name() string
	describe(ch chan<- *prometheus.Desc)
	// collect returns all metrics of the source, or an error and none.
	collect() ([]prometheus.Metric, error)
}

var (
	successDesc = prometheus.NewDesc(
		"strfry_exporter_collect_success",
		"Whether the last collection of this collector succeeded (1) or failed (0).",
		[]string{"collector"}, nil)
	durationDesc = prometheus.NewDesc(
		"strfry_exporter_collect_duration_seconds",
		"How long the last collection of this collector took.",
		[]string{"collector"}, nil)
	lastSuccessDesc = prometheus.NewDesc(
		"strfry_exporter_last_success_timestamp_seconds",
		"Unix time of the last successful collection of this collector (0 if never).",
		[]string{"collector"}, nil)
)

// state remembers when a source last succeeded.
type state struct {
	src source

	mu          sync.Mutex
	lastSuccess time.Time
}

// collectOne collects one source and its self-metrics. It is safe for
// concurrent scrapes.
func collectOne(st *state, now func() time.Time, onError func(string, error), ch chan<- prometheus.Metric) {
	start := now()
	metrics, err := st.src.collect()
	end := now()
	name := st.src.name()

	success := 0.0
	st.mu.Lock()
	if err == nil {
		success = 1
		st.lastSuccess = end
	}
	last := st.lastSuccess
	st.mu.Unlock()

	if err != nil {
		onError(name, err)
	} else {
		for _, m := range metrics {
			ch <- m
		}
	}
	ch <- prometheus.MustNewConstMetric(successDesc, prometheus.GaugeValue, success, name)
	ch <- prometheus.MustNewConstMetric(durationDesc, prometheus.GaugeValue, end.Sub(start).Seconds(), name)
	lastTS := 0.0
	if !last.IsZero() {
		lastTS = float64(last.UnixNano()) / 1e9
	}
	ch <- prometheus.MustNewConstMetric(lastSuccessDesc, prometheus.GaugeValue, lastTS, name)
}
