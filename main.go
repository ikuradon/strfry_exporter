// Command strfry_exporter exports the state of a strfry LMDB database
// (size, free-list, write transactions, reader table) for Prometheus.
//
// It only reads data.mdb's meta pages and lock.mdb's reader table from a
// read-only mount: it does not link liblmdb, take a reader slot, lock
// anything, or share a PID or network namespace with strfry, so it keeps
// running when the relay restarts. Traffic counters come from strfry's own
// /metrics, which Prometheus scrapes directly.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"strconv"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/ikuradon/strfry_exporter/internal/collector"
	"github.com/ikuradon/strfry_exporter/internal/lmdbfile"
)

// version and buildRevision are set with
// -ldflags "-X main.version=... -X main.buildRevision=...".
var (
	version       = "dev"
	buildRevision = ""
)

type options struct {
	dbDir          string
	listen         string
	sampleInterval time.Duration
	lockFormat     uint64
	mutexKind      uint64
	logLevel       slog.Level
	healthcheck    bool
	showVersion    bool
}

func parseFlags(args []string) (options, error) {
	var o options
	fs := flag.NewFlagSet("strfry_exporter", flag.ContinueOnError)
	fs.StringVar(&o.dbDir, "db-dir", "/strfry-db", "directory with strfry's data.mdb and lock.mdb (mount it read-only)")
	fs.StringVar(&o.listen, "listen", ":9777", "address to serve /metrics on")
	fs.DurationVar(&o.sampleInterval, "reader-sample-interval", 5*time.Second, "how often to sample the reader table between scrapes (resolution of strfry_lmdb_oldest_reader_age_seconds)")
	fs.Uint64Var(&o.lockFormat, "lock-format", lmdbfile.DefaultLockFormat, "expected lock.mdb format word; reading stops if it differs")
	fs.Uint64Var(&o.mutexKind, "lock-mutex-kind", lmdbfile.GlibcRobustSharedMutexKind, "expected glibc pthread_mutex_t __kind of lock.mdb's mutexes (checks that strfry's liblmdb was built against glibc); 0 disables the check")
	fs.TextVar(&o.logLevel, "log-level", slog.LevelInfo, "log level (debug, info, warn, error)")
	fs.BoolVar(&o.healthcheck, "healthcheck", false, "probe http://127.0.0.1<listen port>/healthz and exit 0 if it answers (for container healthchecks)")
	fs.BoolVar(&o.showVersion, "version", false, "print the version and exit")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	if o.sampleInterval <= 0 {
		return o, errors.New("-reader-sample-interval must be positive")
	}
	if o.lockFormat > 0xFFFFFFFF {
		return o, errors.New("-lock-format must fit in 32 bits")
	}
	if o.mutexKind > 0xFFFFFFFF {
		return o, errors.New("-lock-mutex-kind must fit in 32 bits")
	}
	return o, nil
}

func revision() string {
	if buildRevision != "" {
		return buildRevision
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" {
				return s.Value
			}
		}
	}
	return "unknown"
}

func main() {
	o, err := parseFlags(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if o.showVersion {
		fmt.Printf("strfry_exporter %s (%s, %s)\n", version, revision(), runtime.Version())
		return
	}
	if o.healthcheck {
		if err := probe(o.listen); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: o.logLevel}))
	slog.SetDefault(logger)
	if err := run(o, logger); err != nil {
		logger.Error("exiting", "err", err)
		os.Exit(1)
	}
}

func run(o options, logger *slog.Logger) error {
	layout, err := lmdbfile.NativeLayout()
	if err != nil {
		return err
	}
	layout.Format = uint32(o.lockFormat)
	layout.MutexKind = uint32(o.mutexKind)

	exp := collector.New(collector.Config{DBDir: o.dbDir, Layout: layout, Logger: logger})
	reg := prometheus.NewRegistry()
	if err := reg.Register(exp); err != nil {
		return err
	}
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name:        "strfry_exporter_build_info",
			Help:        "Build information of strfry_exporter. Always 1.",
			ConstLabels: prometheus.Labels{"version": version, "revision": revision(), "goversion": runtime.Version()},
		}, func() float64 { return 1 }),
	)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go exp.SampleReaders(ctx, o.sampleInterval)

	srv := &http.Server{
		Addr:              o.listen,
		Handler:           handler(reg, logger),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      30 * time.Second,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	logger.Info("listening", "addr", o.listen, "db_dir", o.dbDir, "version", version)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

func handler(reg *prometheus.Registry, logger *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
		ErrorHandling:     promhttp.ContinueOnError,
		Registry:          reg,
		EnableOpenMetrics: true,
	}))
	// Liveness of the process only: an unreadable database is reported in
	// the metrics, not by restarting the container.
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><body><h1>strfry_exporter</h1><p><a href="/metrics">/metrics</a></p></body></html>` + "\n"))
	})
	return mux
}

func probe(listen string) error {
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("healthcheck: bad -listen %q: %w", listen, err)
	}
	if _, err := strconv.Atoi(port); err != nil {
		return fmt.Errorf("healthcheck: bad port in -listen %q", listen)
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + net.JoinHostPort("127.0.0.1", port) + "/healthz")
	if err != nil {
		return fmt.Errorf("healthcheck: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck: status %s", resp.Status)
	}
	return nil
}
