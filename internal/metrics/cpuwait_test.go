package metrics

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

func TestSummariseCPUWait(t *testing.T) {
	quiet := WaitStretch{Wait: 0.02, Run: 0.9, Usage: 1} // slowdown 0.02
	cases := []struct {
		name        string
		st          []WaitStretch
		stalled     float64
		run         int
		hasNormal   bool
		busy        bool
		normal, cov float64
	}{
		{
			// Twice the normal and above the idle floor: stalled.
			name:    "relative",
			st:      append(repeat(quiet, 9), WaitStretch{Wait: 0.5, Run: 1, Usage: 1}),
			stalled: 0.1, run: 1, hasNormal: true, busy: true, normal: 0.02, cov: 0.9,
		},
		{
			// Two runs, of 2 and 3: the longest counts.
			name: "runs",
			st: append(append(append(append(repeat(quiet, 20), repeat(WaitStretch{Wait: 0.5, Run: 1, Usage: 1}, 2)...),
				quiet), repeat(WaitStretch{Wait: 0.5, Run: 1, Usage: 1}, 3)...), quiet),
			stalled: 5.0 / 27, run: 3, hasNormal: true, busy: true, normal: 0.02, cov: 0.9,
		},
		{
			// Twice a tiny normal, but the wait itself is negligible.
			name:    "idle floor",
			st:      append(repeat(WaitStretch{Wait: 0.001, Run: 1, Usage: 1}, 9), WaitStretch{Wait: 0.005, Run: 1, Usage: 1}),
			stalled: 0, hasNormal: true, busy: true, normal: 0.001, cov: 1,
		},
		{
			// Always contended: the normal is high, so only the ceiling
			// can call it stalled, and it does.
			name:    "ceiling",
			st:      repeat(WaitStretch{Wait: 1.2, Run: 1, Usage: 1}, 4),
			stalled: 1, run: 4, hasNormal: true, busy: true, normal: 1.2, cov: 1,
		},
		{
			// Never above MinUsage: no slowdown, no normal, no coverage.
			name: "idle",
			st:   repeat(WaitStretch{Wait: 0.004, Run: 0.001, Usage: 0.001}, 5),
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := SummariseCPUWait(c.st)
			if got.Stretches != len(c.st) {
				t.Errorf("stretches = %d, want %d", got.Stretches, len(c.st))
			}
			if math.Abs(got.Stalled-c.stalled) > 1e-9 {
				t.Errorf("stalled = %v, want %v", got.Stalled, c.stalled)
			}
			if got.LongestRun != c.run {
				t.Errorf("longest run = %d, want %d", got.LongestRun, c.run)
			}
			if got.HasNormal != c.hasNormal || math.Abs(got.Normal-c.normal) > 1e-9 {
				t.Errorf("normal = %v (%v), want %v (%v)", got.Normal, got.HasNormal, c.normal, c.hasNormal)
			}
			if got.Busy != c.busy || math.Abs(got.Coverage-c.cov) > 1e-9 {
				t.Errorf("coverage = %v (%v), want %v (%v)", got.Coverage, got.Busy, c.cov, c.busy)
			}
		})
	}
}

func repeat(s WaitStretch, n int) []WaitStretch {
	out := make([]WaitStretch, n)
	for i := range out {
		out[i] = s
	}
	return out
}

// The quantile is PromQL's, interpolated, so the Go reference and the query
// give the same normal; TestCPUWaitFromSeriesMatchesPromQL checks the bits.
func TestInterpolatedQuantileMatchesPromQL(t *testing.T) {
	if got := interpolatedQuantile([]float64{4, 1, 3, 2}, 0.1); math.Abs(got-1.3) > 1e-9 {
		t.Errorf("p10 of 1..4 = %v, want 1.3", got)
	}
	if got := interpolatedQuantile([]float64{7}, 0.5); got != 7 {
		t.Errorf("median of one value = %v", got)
	}
	// Prometheus weighs the two neighbours, lo*(1-w) + hi*w; lo + w*(hi-lo)
	// is the same number on paper and not always in float64.
	lo, hi, w := 0.1, 0.7, 0.1 // variables: Go folds constant arithmetic exactly
	if got, want := interpolatedQuantile([]float64{hi, lo}, 0.1), float64(lo*(1-w))+float64(hi*w); got != want {
		t.Errorf("p10 of 0.1, 0.7 = %v, want PromQL's %v", got, want)
	}
}

// The agent's series carry the agent pod's own labels and no container names.
// A namespace filter on them matches nothing, and an unsummed join collides
// with the labels it adds.
func TestCPUWaitJoinShape(t *testing.T) {
	wait, _, _ := cpuWaitExprs(selector([]string{"shop"}), `instance!~"10.0.0.1:9105"`)
	if !strings.Contains(wait, `tare_cpu_wait_seconds_total{instance!~"10.0.0.1:9105"}`) {
		t.Errorf("agent side must carry only the instance exclusion: %s", wait)
	}
	if !strings.Contains(wait, `sum by (id) (rate(tare_cpu_wait_seconds_total`) {
		t.Errorf("agent series must be summed by id before the join: %s", wait)
	}
	if !strings.Contains(wait, `container_cpu_usage_seconds_total{namespace=~"shop",container!="",container!="POD"}`) {
		t.Errorf("kubelet side of the join must carry the report's selector: %s", wait)
	}
	if !strings.Contains(wait, "on (id) group_left (namespace,pod,container)") {
		t.Errorf("join must be on id: %s", wait)
	}
	w, r, u := cpuWaitExprs("", "")
	for _, e := range []string{w, r, u, cpuWaitMeanExpr("", "", 24*time.Hour)} {
		if strings.Count(e, "(") != strings.Count(e, ")") || strings.Count(e, "{") != strings.Count(e, "}") {
			t.Errorf("unbalanced: %s", truncate(e))
		}
	}
}

// fixtureStart is the fake clusters' first 5-minute stretch, on a step of
// the rule as Prometheus' would be.
const fixtureStart = 1699999800

// fixtureUsage is container "app"'s usage in the fake agent cluster at every
// stretch, in cores. A power of two: a slowdown s is a wait of exactly
// s*fixtureUsage, and the rule's division gives s back exactly.
const fixtureUsage = 1.0 / 16

// fixtureCoverage is the share of app's CPU time the fake agent saw.
const fixtureCoverage = 0.75

// agentCluster fakes a Prometheus with tare-agent. psi says whether the
// kubelet exports PSI; unknownLayout names an agent that fails a self-check.
// Container "app" ran at fixtureUsage for stretches stretches: candidates are
// its slowdowns at steps (one after another from the first when steps is
// nil), and normal its slowdown at every other stretch. A quiet stretch waits
// under the idle floor for normal < 0.16, so it is not a candidate, as on a
// real cluster.
type agentCluster struct {
	agent, psi    bool
	unknownLayout string
	normal        float64
	stretches     int
	candidates    []float64
	steps         []int
}

// slowdowns is app's slowdown at each stretch from fixtureStart.
func (c agentCluster) slowdowns() []float64 {
	n := c.stretches
	for i := range c.candidates {
		n = max(n, c.step(i)+1)
	}
	out := make([]float64, n)
	for i := range out {
		out[i] = c.normal
	}
	for i, v := range c.candidates {
		out[c.step(i)] = v
	}
	return out
}

func (c agentCluster) step(i int) int {
	if c.steps != nil {
		return c.steps[i]
	}
	return i
}

// now is a pinned time just after app's last stretch, so that a window as
// long as its stretches covers them all.
func (c agentCluster) now() time.Time {
	return time.Unix(fixtureStart+300*int64(max(len(c.slowdowns()), 1)-1), 123e6)
}

// series is app's wait, run or usage at each stretch.
func (c agentCluster) series(f func(slowdown float64) float64) string {
	s := c.slowdowns()
	vals := make([]float64, len(s))
	for i, v := range s {
		vals[i] = f(v)
	}
	return matrix("app", vals, nil)
}

func (c agentCluster) respond(expr string) (string, int) {
	switch {
	case expr == agentPresentExpr:
		if !c.agent {
			return emptyVector, 200
		}
		return vector("", 3), 200
	case strings.Contains(expr, "tare_agent_exits_layout_unknown_total"):
		if c.unknownLayout == "" {
			return emptyVector, 200
		}
		return labelled(map[string]string{"instance": c.unknownLayout}, 1), 200
	case strings.Contains(expr, "tare_agent_"):
		return emptyVector, 200
	case strings.HasPrefix(expr, "sum by (namespace,pod,container) (sum by (id) (rate(tare_cpu_wait_seconds_total"): // W
		return c.series(func(s float64) float64 { return s * fixtureUsage }), 200
	case strings.HasPrefix(expr, "sum by (namespace,pod,container) (sum by (id) (rate(tare_cpu_run_seconds_total"): // R
		return c.series(func(float64) float64 { return fixtureCoverage * fixtureUsage }), 200
	case strings.HasPrefix(expr, "sum by (namespace,pod,container) (max by (id,namespace,pod,container) (rate(container_cpu_usage_seconds_total"): // U
		return c.series(func(float64) float64 { return fixtureUsage }), 200
	case strings.Contains(expr, "avg_over_time(sum by (namespace,pod,container) (sum by (id) (rate(tare_cpu_wait"): // the mean
		return vector("app", 0.01), 200
	case strings.Contains(expr, "container_pressure_cpu_waiting") && !c.psi:
		return emptyVector, 200
	}
	return vector("app", 0.5), 200
}

func labelled(labels map[string]string, v float64) string {
	b, _ := json.Marshal(map[string]any{
		"status": "success",
		"data": map[string]any{"resultType": "vector", "result": []any{
			map[string]any{"metric": labels, "value": []any{1700000000, formatFloat(v)}},
		}},
	})
	return string(b)
}

func matrix(container string, values []float64, steps []int) string {
	pts := make([]any, len(values))
	for i, v := range values {
		step := i
		if steps != nil {
			step = steps[i]
		}
		pts[i] = []any{fixtureStart + 300*step, formatFloat(v)}
	}
	b, _ := json.Marshal(map[string]any{
		"status": "success",
		"data": map[string]any{"resultType": "matrix", "result": []any{
			map[string]any{
				"metric": map[string]string{"namespace": "ns", "pod": "p-0", "container": container},
				"values": pts,
			},
		}},
	})
	return string(b)
}

func healthOf(p *Prom, s Signal) []SignalHealth {
	var out []SignalHealth
	for _, h := range p.Health() {
		if h.Signal == s {
			out = append(out, h)
		}
	}
	return out
}

// The stalled share is the candidates at or above the container's own
// threshold, over every stretch: here normal 0.125, so 0.25 and up counts.
func TestObserveCPUWait(t *testing.T) {
	c := agentCluster{agent: true, normal: 0.125, stretches: 100, candidates: []float64{0.1875, 0.3125, 0.5, 1.5}}
	f := newFakeProm(c.respond)
	defer f.Close()

	p := NewProm(f.URL)
	p.Now = c.now()
	obs, err := p.Observe([]string{"ns"}, 7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	o := obs[Key{Namespace: "ns", Pod: "p-0", Container: "app"}]
	if !o.Has(SigCPUWait) {
		t.Fatal("CPU wait not marked")
	}
	w := o.CPUWait
	if w.Stretches != 100 || !w.HasNormal || math.Abs(w.Normal-0.125) > 1e-12 || !w.Busy || w.Coverage != fixtureCoverage || w.Mean != 0.01 {
		t.Errorf("summary = %+v", w)
	}
	if w.first != fixtureStart || w.last != fixtureStart+99*300 {
		t.Errorf("first, last = %d, %d, want the first and the 100th stretch", w.first, w.last)
	}
	if math.Abs(w.Stalled-0.03) > 1e-9 {
		t.Errorf("stalled = %v, want 0.03 (0.3125, 0.5 and 1.5 of 100 stretches)", w.Stalled)
	}
	if w.LongestRun != 3 {
		t.Errorf("longest run = %d, want 3 (0.3125, 0.5, 1.5 in consecutive steps)", w.LongestRun)
	}
	for _, h := range healthOf(p, SigCPUWait) {
		if !h.OK() {
			t.Errorf("unhealthy CPU wait query on a healthy agent: %+v", h)
		}
	}
}

// A run is broken by a stretch that is not a candidate (step 2, quiet) as
// much as by a candidate under the container's threshold (step 5).
func TestObserveCPUWaitLongestRun(t *testing.T) {
	c := agentCluster{agent: true, normal: 0.125, stretches: 100,
		candidates: []float64{0.5, 0.5, 0.5, 0.5, 0.1875, 0.5, 0.5},
		steps:      []int{0, 1, 3, 4, 5, 6, 7}}
	f := newFakeProm(c.respond)
	defer f.Close()
	p := NewProm(f.URL)
	p.Now = c.now()
	obs, err := p.Observe([]string{"ns"}, 7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if w := obs[Key{Namespace: "ns", Pod: "p-0", Container: "app"}].CPUWait; w.LongestRun != 2 || math.Abs(w.Stalled-0.06) > 1e-9 {
		t.Errorf("want runs of 2 (gap at step 2, sub-threshold at 5) and 6 stalled, got %+v", w)
	}
}

// A container that never waited the normal's floor has no normal, and
// nothing stalled: a candidate waits at least the idle floor, above it.
func TestObserveCPUWaitWithoutNormal(t *testing.T) {
	c := agentCluster{agent: true, normal: 0.008, stretches: 10} // waits 0.0005 s/s
	f := newFakeProm(c.respond)
	defer f.Close()

	p := NewProm(f.URL)
	p.Now = c.now()
	obs, err := p.Observe([]string{"ns"}, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	w := obs[Key{Namespace: "ns", Pod: "p-0", Container: "app"}].CPUWait
	if w.HasNormal || w.Stalled != 0 || w.Stretches != 10 || !w.Busy {
		t.Errorf("want 10 stretches, no normal, nothing stalled, got %+v", w)
	}
}

// An agent failing its self-checks is left out of every CPU wait query, and
// the report header says which node and why.
func TestFailingAgentIsExcluded(t *testing.T) {
	c := agentCluster{agent: true, unknownLayout: "10.0.0.7:9105", normal: 0.125, stretches: 50}
	f := newFakeProm(c.respond)
	defer f.Close()

	p := NewProm(f.URL)
	p.Now = c.now()
	if _, err := p.Observe(nil, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	var queried int
	for _, e := range f.queries() {
		if strings.Contains(e, "tare_cpu_wait_seconds_total{") {
			queried++
			if !strings.Contains(e, `tare_cpu_wait_seconds_total{instance!~"10\\.0\\.0\\.7:9105"}`) {
				t.Errorf("failing agent not excluded: %s", truncate(e))
			}
		}
	}
	if queried == 0 {
		t.Fatal("no CPU wait query was sent")
	}
	var suspect string
	for _, h := range healthOf(p, SigCPUWait) {
		if h.Suspect != "" {
			suspect = h.Suspect
		}
	}
	if !strings.Contains(suspect, "10.0.0.7:9105") || !strings.Contains(suspect, "layout") {
		t.Errorf("health must name the node and the problem, got %q", suspect)
	}
}

// Where PSI works nobody installs the agent, and saying it is missing would
// be noise. Where PSI is missing, its absence is the reason findings are
// UNVERIFIED, and must be said.
func TestAgentAbsenceReportedOnlyWithoutPSI(t *testing.T) {
	for _, psi := range []bool{true, false} {
		f := newFakeProm(agentCluster{psi: psi}.respond)
		p := NewProm(f.URL)
		if _, err := p.Observe(nil, 24*time.Hour); err != nil {
			t.Fatal(err)
		}
		f.Close()
		h := healthOf(p, SigCPUWait)
		if psi && len(h) != 0 {
			t.Errorf("PSI present: agent absence reported anyway: %+v", h)
		}
		if !psi && (len(h) != 1 || h[0].OK()) {
			t.Errorf("PSI absent: agent absence must be reported once, got %+v", h)
		}
		for _, e := range f.queries() {
			if strings.Contains(e, "tare_cpu_wait_seconds_total{") {
				t.Errorf("CPU wait queried with no agent present: %s", truncate(e))
			}
		}
	}
}
