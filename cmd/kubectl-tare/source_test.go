package main

import (
	"context"
	"flag"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/2listic/tare/internal/metrics"
)

// --timeout bounds the report's own queries. buildSource never handed the
// run's context to the source, so a Prometheus that accepted a connection and
// never answered held every report query for the HTTP client's fixed minute,
// or forever through the API server proxy.
func TestBuildSourceCarriesTheRunsDeadline(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	src, err := buildSource(ctx, nil, srv.URL, false)
	if err != nil {
		t.Fatal(err)
	}
	prom := src.(*metrics.Prom)
	if prom.Ctx != ctx {
		t.Error("the source does not carry the run's context")
	}
	done := make(chan error, 1)
	go func() { done <- prom.Ping() }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a query past the deadline returned no error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a query outlived the run's deadline")
	}
}

func TestPromConcurrencyFlag(t *testing.T) {
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	o := defineFlags(fs)
	if o.promConcurrency != 6 {
		t.Errorf("default --prom-concurrency = %d, want 6", o.promConcurrency)
	}
	if err := fs.Parse([]string{"--prom-concurrency", "1"}); err != nil || o.promConcurrency != 1 {
		t.Errorf("--prom-concurrency 1 parsed as %d (%v)", o.promConcurrency, err)
	}
	for _, cmd := range []string{"report", "diff"} {
		if out := helpOutput(t, cmd, "--help"); !strings.Contains(out, "  -prom-concurrency") {
			t.Errorf("%s help does not list --prom-concurrency", cmd)
		}
	}
}
