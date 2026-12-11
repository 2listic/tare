package metrics

import (
	"context"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// span is one request as the transport saw it.
type span struct {
	expr       string
	start, end time.Time
}

// latency delays every request by delay(expr) and records when each one was
// in flight.
type latency struct {
	Transport
	delay func(expr string) time.Duration

	inflight, peak atomic.Int32
	mu             sync.Mutex
	spans          []span
}

func (t *latency) Get(ctx context.Context, path string, params url.Values) ([]byte, error) {
	n := t.inflight.Add(1)
	defer t.inflight.Add(-1)
	for {
		p := t.peak.Load()
		if n <= p || t.peak.CompareAndSwap(p, n) {
			break
		}
	}
	s := span{expr: params.Get("query"), start: time.Now()}
	select {
	case <-time.After(t.delay(s.expr)):
	case <-ctx.Done():
	}
	b, err := t.Transport.Get(ctx, path, params)
	s.end = time.Now()
	t.mu.Lock()
	t.spans = append(t.spans, s)
	t.mu.Unlock()
	return b, err
}

func (t *latency) overlapping(a, b func(expr string) bool) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, x := range t.spans {
		for _, y := range t.spans {
			if a(x.expr) && b(y.expr) && x.start.Before(y.end) && y.start.Before(x.end) {
				return true
			}
		}
	}
	return false
}

func containsAny(subs ...string) func(string) bool {
	return func(e string) bool {
		for _, s := range subs {
			if strings.Contains(e, s) {
				return true
			}
		}
		return false
	}
}

// The run's queries go out as one batch: Observe's, the attribution's, the
// node utilisation's and the CPU wait's are in flight together, not one batch
// after the other, each waiting for the slowest of the one before.
func TestOnePrefetchPutsEveryBatchInFlight(t *testing.T) {
	healthy := agentCluster{agent: true, normal: 0.1, stretches: 100, candidates: []float64{0.2, 0.5}}
	f := newFakeProm(healthy.respond)
	defer f.Close()
	observeCPUp95 := "quantile_over_time(0.95, rate(container_cpu_usage_seconds_total"
	tr := &latency{Transport: NewHTTPTransport(f.URL), delay: func(e string) time.Duration {
		if strings.Contains(e, observeCPUp95) {
			return 400 * time.Millisecond // the slowest of Observe's batch
		}
		return 20 * time.Millisecond
	}}
	p := New(tr)
	p.Concurrency = 200
	p.Now = time.Unix(1700003000, 0)
	p.SetPlacement(map[Key]Placement{{Namespace: "ns", Pod: "p-0", Container: "app"}: {NodeIP: "10.0.0.1"}})
	window := 7 * 24 * time.Hour

	release := p.Prefetch([]string{"ns"}, window)
	releaseNodes := p.PrefetchNodes(window)
	if _, err := p.Observe([]string{"ns"}, window); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ObserveNodes([]string{"10.0.0.1"}, window); err != nil {
		t.Fatal(err)
	}
	releaseNodes()
	release()

	sel := selector([]string{"ns"})
	observeBatch := len(observeQueries(sel, window)) + len(restartQueries(sel, window))
	biggest := max(observeBatch, len(cpuWaitQueries(sel, "", window)), len(nodeQueries(window)), 2)
	if peak := int(tr.peak.Load()); peak <= biggest {
		t.Errorf("peak in flight %d, no more than the biggest single batch (%d)", peak, biggest)
	}
	isObserveP95 := containsAny(observeCPUp95)
	for name, other := range map[string]func(string) bool{
		"attribution":       containsAny("kube_pod_owner", "kube_replicaset_owner"),
		"node utilisation":  containsAny(`node_cpu_seconds_total{mode!="idle"}`),
		"cpu-wait presence": func(e string) bool { return e == agentPresentExpr },
		"cpu-wait set":      containsAny("count_over_time((sum by (namespace,pod,container) (sum by (id)"),
	} {
		if !tr.overlapping(isObserveP95, other) {
			t.Errorf("the %s queries did not run while Observe's slowest query was in flight", name)
		}
	}
	if n := tr.inflight.Load(); n != 0 {
		t.Errorf("%d requests still in flight after release", n)
	}
}

// Prefetching changes nothing but the timing: the same observations and
// health, every expression sent once, and nothing sent that the run would not
// have asked for except the cheap tare-agent self-checks.
func TestPrefetchGivesIdenticalResults(t *testing.T) {
	window := 7 * 24 * time.Hour
	run := func(t *testing.T, respond func(string) (string, int), prefetch bool) (*Prom, *fakeProm, map[Key]*Observation, map[string]NodeObservation, map[VMKey]*VMObservation, error) {
		f := newFakeProm(respond)
		t.Cleanup(f.Close)
		p := New(NewHTTPTransport(f.URL))
		p.Now = time.Unix(1700003000, 123456789)
		p.SetPlacement(map[Key]Placement{{Namespace: "ns", Pod: "p-0", Container: "app"}: {NodeIP: "10.0.0.1"}})
		if prefetch {
			defer p.Prefetch([]string{"ns"}, window)()
			defer p.PrefetchNodes(window)()
			defer p.PrefetchVMs([]string{"ns"}, window)()
		}
		obs, err := p.Observe([]string{"ns"}, window)
		if err != nil {
			return p, f, nil, nil, nil, err
		}
		nodes, _ := p.ObserveNodes([]string{"10.0.0.1"}, window)
		vms, _ := p.ObserveVMs([]string{"ns"}, window)
		return p, f, obs, nodes, vms, nil
	}
	// Prefetch sends the CPU wait set and its range queries once the agent is
	// found, before Observe knows whether an instant query fails; when one
	// does, Observe stops there and never asks the rest.
	cpuWaitRanges := []string{stalledCandidatesExpr(selector([]string{"ns"}), ""), nodeQueueExpr, nodeBusyExpr,
		nodeMinutesExpr, waitedExpr(selector([]string{"ns"}), "")}
	speculative := func(e string) bool {
		return strings.Contains(e, "tare_agent_") || slices.Contains(exprs(cpuWaitQueries(selector([]string{"ns"}), "", window)), e) ||
			slices.Contains(cpuWaitRanges, e)
	}
	for name, respond := range queryFixtures() {
		t.Run(name, func(t *testing.T) {
			p0, f0, obs0, nodes0, vms0, err0 := run(t, respond, false)
			p1, f1, obs1, nodes1, vms1, err1 := run(t, respond, true)
			if (err0 == nil) != (err1 == nil) || (err0 != nil && err0.Error() != err1.Error()) {
				t.Fatalf("errors differ: %v / %v", err0, err1)
			}
			if !reflect.DeepEqual(obs0, obs1) || !reflect.DeepEqual(nodes0, nodes1) || !reflect.DeepEqual(vms0, vms1) {
				t.Errorf("observations differ:\n plain:    %s\n prefetch: %s", dumpObs(obs0), dumpObs(obs1))
			}
			if !reflect.DeepEqual(p0.Health(), p1.Health()) {
				t.Errorf("health differs:\n plain:    %+v\n prefetch: %+v", p0.Health(), p1.Health())
			}
			if name == "cpu-wait query fails" && !slices.ContainsFunc(p0.Health(), func(h SignalHealth) bool { return h.Signal == SigCPUWait && h.Err != nil }) {
				t.Fatal("the fixture failed no CPU wait query")
			}
			if err0 != nil {
				return // a failed run stops early; the batch had already gone out
			}
			sent := map[string]int{}
			for _, q := range f1.queries() {
				sent[q]++
				if sent[q] == 2 {
					t.Errorf("sent twice: %s", truncate(q))
				}
			}
			plain := f0.queries()
			for _, q := range plain {
				if sent[q] == 0 {
					t.Errorf("the prefetched run never asked: %s", truncate(q))
				}
			}
			for q := range sent {
				if !slices.Contains(plain, q) && !speculative(q) {
					t.Errorf("prefetched a query the run does not ask: %s", truncate(q))
				}
			}
		})
	}
}

// queryFixtures are clusters the batch must answer exactly as one query at a
// time does: each agent and PSI combination, failing signals, VMs and nodes.
func queryFixtures() map[string]func(string) (string, int) {
	failing := func(match string, next func(string) (string, int)) func(string) (string, int) {
		return func(expr string) (string, int) {
			if strings.Contains(expr, match) {
				return `{"status":"error","error":"boom"}`, 400
			}
			return next(expr)
		}
	}
	healthy := agentCluster{agent: true, normal: 0.1, stretches: 100, candidates: []float64{0.15, 0.2, 0.5, 1.3}}
	return map[string]func(string) (string, int){
		"agent":                healthy.respond,
		"no agent, PSI":        agentCluster{psi: true}.respond,
		"no agent, no PSI":     agentCluster{}.respond,
		"optional query fails": failing("container_oom_events_total", healthy.respond),
		"required query fails": failing("max_over_time(container_memory_working_set_bytes", healthy.respond),
		"cpu-wait query fails": failing("min_over_time(timestamp(sum by", healthy.respond),
		"all signals":          func(string) (string, int) { return vector("app", 1.5), 200 },
		"VMs":                  func(string) (string, int) { return vmVector(dbVMI, 2), 200 },
		"nodes":                func(string) (string, int) { return instanceVector(map[string]float64{"10.0.0.1:9100": 0.3}), 200 },
	}
}
