package metrics

import (
	"context"
	"fmt"
	"hash/fnv"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// probe wraps a transport: it delays every request by an amount fixed by its
// expression, so concurrent requests finish out of list order, and it records
// how many were in flight at once and what time= each instant query carried.
type probe struct {
	Transport
	delay          time.Duration
	inflight, peak atomic.Int32

	mu    sync.Mutex
	times []string
}

func (t *probe) Get(ctx context.Context, path string, params url.Values) ([]byte, error) {
	n := t.inflight.Add(1)
	defer t.inflight.Add(-1)
	for {
		p := t.peak.Load()
		if n <= p || t.peak.CompareAndSwap(p, n) {
			break
		}
	}
	if path == "/api/v1/query" {
		t.mu.Lock()
		t.times = append(t.times, params.Get("time"))
		t.mu.Unlock()
	}
	if t.delay > 0 {
		h := fnv.New32a()
		h.Write([]byte(params.Get("query")))
		time.Sleep(t.delay * time.Duration(1+h.Sum32()%4))
	}
	return t.Transport.Get(ctx, path, params)
}

// observeAt runs the whole report's query set at one concurrency. Now is
// fixed, so the two runs compared below differ only in how they fetch.
func observeAt(t *testing.T, respond func(string) (string, int), concurrency int, window time.Duration) (*Prom, *probe, map[Key]*Observation, map[string]NodeObservation, map[VMKey]*VMObservation, error) {
	t.Helper()
	f := newFakeProm(respond)
	t.Cleanup(f.Close)
	tr := &probe{Transport: NewHTTPTransport(f.URL), delay: time.Millisecond}
	p := New(tr)
	p.Concurrency = concurrency
	p.Now = time.Unix(1700003000, 123456789)
	p.SetPlacement(map[Key]Placement{{Namespace: "ns", Pod: "p-0", Container: "app"}: {NodeIP: "10.0.0.1"}})
	obs, err := p.Observe([]string{"ns"}, window)
	if err != nil {
		return p, tr, nil, nil, nil, err
	}
	nodes, err := p.ObserveNodes([]string{"10.0.0.1"}, window)
	if err != nil {
		t.Fatal(err)
	}
	vms, err := p.ObserveVMs([]string{"ns"}, window)
	if err != nil {
		t.Fatal(err)
	}
	return p, tr, obs, nodes, vms, nil
}

// Fetching concurrently must change nothing but the wall time: the same
// observations, the same signal health in the same order, against every
// fixture the package already trusts.
func TestConcurrentQueriesGiveIdenticalResults(t *testing.T) {
	failing := func(match string, next func(string) (string, int)) func(string) (string, int) {
		return func(expr string) (string, int) {
			if strings.Contains(expr, match) {
				return `{"status":"error","error":"boom"}`, 400
			}
			return next(expr)
		}
	}
	healthy := agentCluster{agent: true, normal: 0.1, stretches: 100, candidates: []float64{0.15, 0.2, 0.5, 1.3}}
	fixtures := map[string]func(string) (string, int){
		"agent":                 healthy.respond,
		"agent, gaps":           agentCluster{agent: true, normal: 0.1, stretches: 100, candidates: []float64{0.5, 0.5, 0.5, 0.5, 0.15, 0.5, 0.5}, steps: []int{0, 1, 3, 4, 5, 6, 7}}.respond,
		"failing agent":         agentCluster{agent: true, unknownLayout: "10.0.0.7:9105", normal: 0.1, stretches: 50}.respond,
		"no agent, PSI":         agentCluster{psi: true}.respond,
		"no agent, no PSI":      agentCluster{}.respond,
		"optional query fails":  failing("container_oom_events_total", healthy.respond),
		"CPU wait series fails": failing("rate(tare_cpu_run_seconds_total", healthy.respond),
		"CPU wait mean fails":   failing("avg_over_time(sum by (namespace,pod,container) (sum by (id)", healthy.respond),
		"owner query fails":     failing("kube_replicaset_owner", healthy.respond),
		"node query fails":      failing("node_cpu_seconds_total{mode!=\"idle\"}", healthy.respond),
		"VM query fails":        failing("vcpu_delay", healthy.respond),
		"all signals":           func(string) (string, int) { return vector("app", 1.5), 200 },
		"dead PSI": func(expr string) (string, int) {
			if strings.Contains(expr, "pressure") {
				return vector("app", 0), 200
			}
			return vector("app", 1.5), 200
		},
		"VMs":   func(string) (string, int) { return vmVector(dbVMI, 2), 200 },
		"nodes": func(string) (string, int) { return instanceVector(map[string]float64{"10.0.0.1:9100": 0.3}), 200 },
	}
	for name, respond := range fixtures {
		for _, window := range []time.Duration{time.Hour, 7 * 24 * time.Hour} {
			t.Run(name+"/"+durationString(window), func(t *testing.T) {
				p1, _, obs1, nodes1, vms1, err1 := observeAt(t, respond, 1, window)
				p6, _, obs6, nodes6, vms6, err6 := observeAt(t, respond, 6, window)
				if (err1 == nil) != (err6 == nil) || (err1 != nil && err1.Error() != err6.Error()) {
					t.Fatalf("errors differ: %v / %v", err1, err6)
				}
				if !reflect.DeepEqual(obs1, obs6) {
					t.Errorf("observations differ:\n 1: %s\n 6: %s", dumpObs(obs1), dumpObs(obs6))
				}
				if !reflect.DeepEqual(nodes1, nodes6) || !reflect.DeepEqual(vms1, vms6) {
					t.Errorf("node or VM observations differ")
				}
				if !reflect.DeepEqual(p1.Health(), p6.Health()) {
					t.Errorf("health differs:\n 1: %+v\n 6: %+v", p1.Health(), p6.Health())
				}
			})
		}
	}
}

func dumpObs(m map[Key]*Observation) string {
	var b strings.Builder
	for k, o := range m {
		fmt.Fprintf(&b, "%s: %+v; ", k.Container, *o)
	}
	return b.String()
}

// When two required signals fail, the run names the one a sequential run
// would have met first, however the requests complete. Here the later one
// (memory) answers long before the earlier one (cpu-peak).
func TestConcurrentQueriesReportTheFirstRequiredFailure(t *testing.T) {
	respond := func(expr string) (string, int) {
		if strings.Contains(expr, "max_over_time(rate(container_cpu_usage_seconds_total") ||
			strings.Contains(expr, "max_over_time(container_memory_working_set_bytes") {
			return `{"status":"error","error":"bad"}`, 400
		}
		return vector("app", 1), 200
	}
	var msgs []string
	for _, c := range []int{1, 6} {
		_, _, _, _, _, err := observeAt(t, respond, c, 24*time.Hour)
		if err == nil {
			t.Fatalf("concurrency %d: a failed required signal returned no error", c)
		}
		msgs = append(msgs, err.Error())
	}
	if msgs[0] != msgs[1] || !strings.Contains(msgs[0], "required signal "+string(SigCPUPeak)) {
		t.Errorf("want the cpu-peak failure at both settings, got %q and %q", msgs[0], msgs[1])
	}
}

// The point of the change: more than one request in flight. And the escape
// hatch: --prom-concurrency 1 is the sequential run it replaced.
func TestConcurrencyBoundsRequestsInFlight(t *testing.T) {
	healthy := agentCluster{agent: true, normal: 0.1, stretches: 100, candidates: []float64{0.2, 0.5}}
	for _, c := range []struct {
		concurrency int
		check       func(peak int32) bool
	}{
		{1, func(p int32) bool { return p == 1 }},
		{6, func(p int32) bool { return p > 1 && p <= 6 }},
	} {
		_, tr, _, _, _, err := observeAt(t, healthy.respond, c.concurrency, 7*24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if peak := tr.peak.Load(); !c.check(peak) {
			t.Errorf("concurrency %d: peak in flight %d", c.concurrency, peak)
		}
	}
}

// The bound is the run's, not a batch's: every batch a run starts, all at
// once and overlapping, and direct queries sent alongside them share it. With
// a pool per batch, --prom-concurrency 1 still had six requests in flight.
// The whole run is also checked to finish: slots must not deadlock however
// the batches overlap.
func TestConcurrencyBoundsTheWholeRun(t *testing.T) {
	healthy := agentCluster{agent: true, normal: 0.1, stretches: 100, candidates: []float64{0.2, 0.5}}
	for _, concurrency := range []int{1, 2} {
		f := newFakeProm(healthy.respond)
		tr := &probe{Transport: NewHTTPTransport(f.URL), delay: time.Millisecond}
		p := New(tr)
		p.Concurrency = concurrency
		p.Now = time.Unix(1700003000, 0)
		window := 7 * 24 * time.Hour
		ns := []string{"ns"}

		done := make(chan error, 1)
		go func() {
			releases := []func(){p.Prefetch(ns, window), p.PrefetchNodes(window), p.PrefetchVMs(ns, window)}
			p.SetPlacement(map[Key]Placement{{Namespace: "ns", Pod: "p-0", Container: "app"}: {NodeIP: "10.0.0.1"}})
			var wg sync.WaitGroup
			for range 3 {
				wg.Add(1)
				go func() { defer wg.Done(); p.query("count(up)") }()
			}
			_, err := p.Observe(ns, window)
			if err == nil {
				_, err = p.ObserveNodes([]string{"10.0.0.1"}, window)
			}
			if err == nil {
				_, err = p.ObserveVMs(ns, window)
			}
			wg.Wait()
			for _, r := range releases {
				r()
			}
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("concurrency %d: the run did not finish", concurrency)
		}
		f.Close()
		if peak := tr.peak.Load(); peak != int32(concurrency) {
			t.Errorf("concurrency %d: peak in flight %d", concurrency, peak)
		}
	}
}

// A request waiting for a slot gives up when the run's context ends, rather
// than waiting for one that a hung request holds.
func TestWaitingForASlotHonoursTheContext(t *testing.T) {
	release := make(chan struct{})
	f := newFakeProm(func(string) (string, int) { <-release; return emptyVector, 200 })
	defer f.Close()
	defer close(release)

	p := NewProm(f.URL)
	p.Concurrency = 1
	go p.instantQuery(context.Background(), "hung")
	for tr := time.Now(); ; time.Sleep(time.Millisecond) {
		p.mu.Lock()
		held := p.slots != nil && len(p.slots) == 1
		p.mu.Unlock()
		if held {
			break
		}
		if time.Since(tr) > 5*time.Second {
			t.Fatal("the first request never took the slot")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := p.instantQuery(ctx, "waiting"); err != context.DeadlineExceeded {
		t.Errorf("want the context's error while waiting for a slot, got %v", err)
	}
}

// Every instant query of a run is evaluated at the same moment. Without time=
// each one was evaluated at its own "now", and on a slow run those drifted by
// minutes, so the signals of one container described different windows.
func TestInstantQueriesShareOneEvaluationTime(t *testing.T) {
	healthy := agentCluster{agent: true, normal: 0.1, stretches: 100, candidates: []float64{0.2, 0.5}}
	f := newFakeProm(healthy.respond)
	defer f.Close()
	tr := &probe{Transport: NewHTTPTransport(f.URL)}
	p := New(tr)
	if _, err := p.AvailableWindow([]string{"ns"}, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Observe([]string{"ns"}, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	p.ObserveNodes([]string{"10.0.0.1"}, 24*time.Hour)
	p.ObserveVMs(nil, 24*time.Hour)
	if len(tr.times) < 20 {
		t.Fatalf("only %d instant queries seen", len(tr.times))
	}
	for _, ts := range tr.times {
		if ts == "" || ts != tr.times[0] {
			t.Fatalf("instant queries evaluated at different times: %q", tr.times)
		}
	}
}

// A run's deadline reaches the request in flight: a Prometheus that never
// answers is given up on when the context ends, not after a fixed timeout.
func TestCancelledContextAbortsQuery(t *testing.T) {
	release := make(chan struct{})
	f := newFakeProm(func(string) (string, int) { <-release; return emptyVector, 200 })
	defer f.Close()
	defer close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	p := NewProm(f.URL)
	p.Ctx = ctx
	done := make(chan error, 1)
	go func() { _, err := p.Observe(nil, time.Hour); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a cancelled run returned no error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("query did not stop when its context ended")
	}
}

// Progress is reported once per query of a batch, numbered against the batch.
func TestProgressCountsEveryQuery(t *testing.T) {
	f := newFakeProm(func(string) (string, int) { return vector("app", 1), 200 })
	defer f.Close()
	var mu sync.Mutex
	var lines []string
	p := NewProm(f.URL)
	p.Progress = func(done, total int, name string, took time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf("%d/%d %s", done, total, name))
	}
	if _, err := p.ObserveVMs(nil, time.Hour); err != nil {
		t.Fatal(err)
	}
	n := len(vmQueries(nil, time.Hour))
	if len(lines) != n {
		t.Fatalf("want %d progress lines, got %d: %q", n, len(lines), lines)
	}
	if !strings.HasPrefix(lines[n-1], fmt.Sprintf("%d/%d ", n, n)) {
		t.Errorf("last line %q does not count to %d", lines[n-1], n)
	}
}

// Progress counts the whole run, not each batch: a second batch adds its
// queries to the total, done climbs by one per query to the end, and calls
// never overlap, so a progress bar can draw from them directly.
func TestProgressCountsTheWholeRun(t *testing.T) {
	f := newFakeProm(func(string) (string, int) { return vector("app", 1), 200 })
	defer f.Close()
	type call struct{ done, total int }
	var (
		mu     sync.Mutex
		calls  []call
		inside int32
	)
	p := NewProm(f.URL)
	p.Progress = func(done, total int, name string, took time.Duration) {
		if atomic.AddInt32(&inside, 1) != 1 {
			t.Error("progress calls overlap")
		}
		time.Sleep(time.Millisecond)
		mu.Lock()
		calls = append(calls, call{done, total})
		mu.Unlock()
		atomic.AddInt32(&inside, -1)
	}
	if _, err := p.ObserveVMs(nil, time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ObserveNodes([]string{"10.0.0.1"}, time.Hour); err != nil {
		t.Fatal(err)
	}
	n := len(vmQueries(nil, time.Hour)) + len(nodeQueries(time.Hour))
	if len(calls) != n {
		t.Fatalf("want %d progress calls, got %d: %v", n, len(calls), calls)
	}
	for i, c := range calls {
		if c.done != i+1 {
			t.Errorf("call %d: done %d, want %d", i, c.done, i+1)
		}
		if i > 0 && c.total < calls[i-1].total {
			t.Errorf("call %d: total went down from %d to %d", i, calls[i-1].total, c.total)
		}
		if c.done > c.total {
			t.Errorf("call %d: done %d is past total %d", i, c.done, c.total)
		}
	}
	if last := calls[n-1]; last.done != n || last.total != n {
		t.Errorf("the run ends at %d/%d, want %d/%d", last.done, last.total, n, n)
	}
}

// The per-request ceiling is the run's --timeout, not a fixed minute: a
// month-long percentile on a busy Prometheus can take longer than that and
// still be worth waiting for.
func TestHTTPTransportHasNoFixedTimeout(t *testing.T) {
	if to := NewHTTPTransport("http://prom:9090").Client.Timeout; to != 0 {
		t.Errorf("fixed client timeout %v overrides the run's deadline", to)
	}
}
