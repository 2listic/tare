package metrics

import (
	"context"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The order a run sends its queries in (issue #19). Every answer is evaluated
// at the pinned time, so the order changes when the run ends, not what it
// reports: TestPrefetchGivesIdenticalResults holds for any order. These tests
// pin the order itself.

// gate holds every request hold matches until each of want distinct requests
// trigger matches has arrived, or until a timeout, which it records: a held
// request that had to time out means the run waited for it before sending
// what would have released it.
type gate struct {
	Transport
	hold, trigger func(string) bool
	want          int

	mu       sync.Mutex
	seen     map[string]bool
	open     chan struct{}
	timedOut atomic.Bool
}

func newGate(t Transport, hold, trigger func(string) bool, want int) *gate {
	return &gate{Transport: t, hold: hold, trigger: trigger, want: want, seen: map[string]bool{}, open: make(chan struct{})}
}

func (g *gate) Get(ctx context.Context, path string, params url.Values) ([]byte, error) {
	e := params.Get("query")
	if g.trigger(e) {
		g.mu.Lock()
		if !g.seen[e] {
			g.seen[e] = true
			if len(g.seen) == g.want {
				close(g.open)
			}
		}
		g.mu.Unlock()
	}
	if g.hold(e) {
		select {
		case <-g.open:
		case <-time.After(3 * time.Second):
			g.timedOut.Store(true)
		case <-ctx.Done():
		}
	}
	return g.Transport.Get(ctx, path, params)
}

// The CPU wait queries can start only once the tare-agent is known present
// and its self-checks are in, so those four go out before anything else: at
// the back of the batch they held up the slowest queries of the run.
func TestPrefetchSendsTheAgentChecksFirst(t *testing.T) {
	healthy := agentCluster{agent: true, normal: 0.1, stretches: 100, candidates: []float64{0.2, 0.5}}
	f := newFakeProm(healthy.respond)
	defer f.Close()
	p := New(NewHTTPTransport(f.URL))
	p.Concurrency = 1
	p.Now = time.Unix(1700003000, 0)
	window := 7 * 24 * time.Hour

	release := p.Prefetch([]string{"ns"}, window)
	if _, err := p.Observe([]string{"ns"}, window); err != nil {
		t.Fatal(err)
	}
	release()

	want := []string{agentPresentExpr}
	for _, c := range agentSelfCheckQueries(window) {
		want = append(want, c.expr)
	}
	seen := f.queries()
	if len(seen) < len(want) || !slices.Equal(seen[:len(want)], want) {
		t.Errorf("first requests:\n got  %q\n want %q", truncateAll(seen[:min(len(seen), len(want))]), truncateAll(want))
	}
}

// Within a batch the most expensive queries go first, so that none of them
// is left running alone at the end while the other workers have nothing to
// do. The startup peaks evaluate a rate every minute over the window, five
// times the steps of the five-minute queries before them in the list.
func TestPrefetchSendsTheSlowestFirst(t *testing.T) {
	f := newFakeProm(agentCluster{}.respond)
	defer f.Close()
	p := New(NewHTTPTransport(f.URL))
	p.Concurrency = 1
	p.Now = time.Unix(1700003000, 0)
	window := 7 * 24 * time.Hour

	release := p.Prefetch([]string{"ns"}, window)
	if _, err := p.Observe([]string{"ns"}, window); err != nil {
		t.Fatal(err)
	}
	release()

	seen := f.queries()
	at := func(match string) int {
		return slices.IndexFunc(seen, func(e string) bool { return strings.Contains(e, match) })
	}
	cpuP95 := at("quantile_over_time(0.95, rate(container_cpu_usage_seconds_total")
	startup := at("container_start_time_seconds")
	memMax := at("max_over_time(container_memory_working_set_bytes")
	if cpuP95 < 0 || startup < 0 || memMax < 0 {
		t.Fatalf("a query was never sent: cpu p95 %d, startup %d, memory max %d", cpuP95, startup, memMax)
	}
	if startup > cpuP95 {
		t.Errorf("a startup peak (request %d) went out after the CPU p95 (request %d)", startup, cpuP95)
	}
	if cpuP95 > memMax {
		t.Errorf("the CPU p95 subquery (request %d) went out after the plain memory max (request %d)", cpuP95, memMax)
	}
}

// The CPU wait range queries do not depend on the instant ones' answers, so
// they go out with them: after them, the stalled candidates (the slowest
// query of the run) started last and ran alone.
func TestCPUWaitRangeQueriesGoOutWithTheInstantOnes(t *testing.T) {
	healthy := agentCluster{agent: true, normal: 0.1, stretches: 100, candidates: []float64{0.2, 0.5}}
	f := newFakeProm(healthy.respond)
	defer f.Close()
	window := 7 * 24 * time.Hour
	instants := exprs(cpuWaitQueries(selector([]string{"ns"}), "", window))
	isRange := func(e string) bool { return strings.Contains(e, " or (") || e == nodeQueueExpr }
	g := newGate(NewHTTPTransport(f.URL), func(e string) bool { return slices.Contains(instants, e) }, isRange, 2)
	p := New(g)
	p.Now = time.Unix(1700003000, 0)
	p.SetPlacement(map[Key]Placement{{Namespace: "ns", Pod: "p-0", Container: "app"}: {NodeIP: "10.0.0.1"}})

	release := p.Prefetch([]string{"ns"}, window)
	if _, err := p.Observe([]string{"ns"}, window); err != nil {
		t.Fatal(err)
	}
	release()
	if g.timedOut.Load() {
		t.Error("the stalled candidates and node range queries were sent only after the CPU wait instant queries were answered")
	}
}

// The node of a restarted pod is asked as soon as the restart count says
// something restarted, not after every other query of Observe.
func TestRestartNodeGoesOutOnceARestartIsSeen(t *testing.T) {
	f := newFakeProm(restartCluster(1700000000, true))
	defer f.Close()
	window := 7 * 24 * time.Hour
	g := newGate(NewHTTPTransport(f.URL), containsAny("kube_pod_owner", "kube_replicaset_owner"), containsAny("kube_pod_info"), 1)
	p := New(g)
	p.Now = time.Unix(1700003000, 0)

	release := p.Prefetch([]string{"ns"}, window)
	obs, err := p.Observe([]string{"ns"}, window)
	release()
	if err != nil {
		t.Fatal(err)
	}
	if g.timedOut.Load() {
		t.Error("the restarted pod's node was asked only after the attribution was answered")
	}
	if o := obs[Key{Namespace: "ns", Pod: "p-0", Container: "app"}]; o == nil || o.Node != "node-a" {
		t.Errorf("node of the restarted pod: %+v", o)
	}
}

func truncateAll(es []string) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = truncate(e)
	}
	return out
}
