package main

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

func TestParseFlags(t *testing.T) {
	o, err := parseFlags(nil)
	if err != nil {
		t.Fatal(err)
	}
	if o.dbDir != "/strfry-db" || o.listen != ":9777" || o.lockFormat != 0x10001 || o.mutexKind != 0x90 {
		t.Fatalf("defaults: %+v", o)
	}
	for _, args := range [][]string{
		{"-reader-sample-interval=0"},
		{"-lock-format=0x100000000"},
		{"-lock-mutex-kind=0x100000000"},
		{"extra"},
		{"-log-level=loud"},
	} {
		if _, err := parseFlags(args); err == nil {
			t.Errorf("%v: want error", args)
		}
	}
}

func TestHandler(t *testing.T) {
	reg := prometheus.NewRegistry()
	reg.MustRegister(prometheus.NewGauge(prometheus.GaugeOpts{Name: "x", Help: "x"}))
	srv := httptest.NewServer(handler(reg, slog.New(slog.NewTextHandler(io.Discard, nil))))
	defer srv.Close()

	for path, want := range map[string]string{"/metrics": "# TYPE x gauge", "/healthz": "ok", "/": "/metrics"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(body), want) {
			t.Errorf("%s: %d %q", path, resp.StatusCode, body)
		}
	}
	if resp, err := http.Get(srv.URL + "/nope"); err != nil || resp.StatusCode != 404 {
		t.Errorf("/nope: %v %v", resp, err)
	} else {
		resp.Body.Close()
	}
}

func TestProbe(t *testing.T) {
	if err := probe("nonsense"); err == nil {
		t.Error("bad listen: want error")
	}
	if err := probe(":1"); err == nil {
		t.Error("closed port: want error")
	}
}
