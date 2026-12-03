package main

import (
	"strings"
	"testing"

	"github.com/2listic/tare/internal/discover"
	"github.com/2listic/tare/internal/metrics"
	"github.com/2listic/tare/internal/report"
)

// Three uncovered replicas of one workload are one NO-DATA row, not three, and
// "the rest have other pods covered" must not be said of them.
func TestCoverageSplitsPodsFromRows(t *testing.T) {
	pod := func(workload, name string) discover.Container {
		return discover.Container{Namespace: "ns", Pod: name, Name: "app", Workload: workload}
	}
	containers := []discover.Container{
		pod("Deployment/dark", "dark-1"), pod("Deployment/dark", "dark-2"), pod("Deployment/dark", "dark-3"),
		pod("Deployment/half", "half-1"), pod("Deployment/half", "half-2"),
		pod("Deployment/lit", "lit-1"),
	}
	seen := &metrics.Observation{Samples: 100}
	obs := map[metrics.Key]*metrics.Observation{
		{Namespace: "ns", Pod: "half-1", Container: "app"}: seen,
		{Namespace: "ns", Pod: "lit-1", Container: "app"}:  seen,
		// An entry with nothing in it is not coverage.
		{Namespace: "ns", Pod: "dark-1", Container: "app"}: {},
	}
	note, got := coverageNote(containers, obs)
	want := report.Coverage{Missing: 4, Total: 6, Dark: 3, DarkRows: 1}
	if got != want {
		t.Fatalf("coverage = %+v, want %+v", got, want)
	}
	if split := "3 in 1 NO-DATA row; 1 in rows sized from their other pods"; got.Split() != split {
		t.Errorf("split = %q, want %q", got.Split(), split)
	}
	if note == "" {
		t.Error("partial coverage produced no note")
	}

	if note, got := coverageNote(containers[5:], obs); note != "" || got != (report.Coverage{}) {
		t.Errorf("full coverage reported a gap: %q %+v", note, got)
	}
}

// A Pending pod has not run and a finished one may have ended between two
// scrapes: with no series, neither is a gap in the backend. A test cluster
// reported "only 71 of 81" for one Pending provisioner (7 containers), two
// CronJob runs and a pod started minutes earlier. A finished pod that was
// scraped still counts as coverage.
func TestCoverageIgnoresPodsThatCannotHaveSeries(t *testing.T) {
	ct := func(pod string, pending, finished bool) discover.Container {
		return discover.Container{Namespace: "ns", Pod: pod, Name: "app", Workload: "Deployment/" + pod,
			Pending: pending, Finished: finished}
	}
	containers := []discover.Container{
		ct("running", false, false),
		ct("waiting", true, false),
		ct("done-unscraped", false, true),
		ct("done-scraped", false, true),
	}
	seen := &metrics.Observation{Samples: 100}
	obs := map[metrics.Key]*metrics.Observation{
		{Namespace: "ns", Pod: "running", Container: "app"}:      seen,
		{Namespace: "ns", Pod: "done-scraped", Container: "app"}: seen,
	}
	if note, got := coverageNote(containers, obs); note != "" || got != (report.Coverage{}) {
		t.Errorf("report: Pending/finished pods reported as a gap: %q %+v", note, got)
	}
	covered := map[metrics.Key]bool{}
	for k := range obs {
		covered[k] = true
	}
	if note, ok := coverageVerdict(containers, covered, true); !ok || note != "all 2 containers in scope have metrics" {
		t.Errorf("check: %q ok=%v, want 2 of 2", note, ok)
	}

	// Negative control: the same running pod unscraped is still a gap.
	delete(obs, metrics.Key{Namespace: "ns", Pod: "running", Container: "app"})
	delete(covered, metrics.Key{Namespace: "ns", Pod: "running", Container: "app"})
	if _, got := coverageNote(containers, obs); got.Missing != 1 || got.Total != 2 {
		t.Errorf("report: running pod without series: %+v, want 1 missing of 2", got)
	}
	if note, ok := coverageVerdict(containers, covered, true); ok || !strings.Contains(note, "only 1 of 2") {
		t.Errorf("check: %q ok=%v, want only 1 of 2", note, ok)
	}
}
