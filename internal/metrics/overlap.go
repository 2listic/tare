package metrics

import (
	"sync"
	"time"
)

// One batch for the run (issue #19).
//
// Observe, the attribution, the CPU wait rule, the node and the VM queries
// each prefetch their own list, and each list waited for the slowest query of
// the one before. Their expressions depend on the namespaces and the window
// only, so the command starts them all at once, as soon as the window is
// known, while it is still reading the cluster: Prefetch, then PrefetchNodes
// and PrefetchVMs once the inventory says they will be asked. Each function's
// own prefetch then finds its requests pending and starts nothing new, and
// its apply loop runs exactly as before, in order. The answers are the same
// because every request is evaluated at the pinned time.
//
// What is in a batch must be asked by the code it stands for with the same
// expression, or it is only a wasted request: overlap_test.go checks every
// expression is sent once and only when the run asks for it.

// Prefetch starts every query of Observe whose expression is known from the
// namespaces and the window, the attribution's, and the CPU wait rule's
// presence check and self-checks. The self-checks are cheap, and asked even
// if no agent is found. release must be called when the run is done with
// Prometheus.
//
// The order is chosen to leave no Prometheus core idle (see slowestFirst):
//
//   - the presence check and the self-checks go first, because every CPU wait
//     query waits for them; then the rest, slowest first;
//   - once the agent is found present and its self-checks answered, the CPU
//     wait instant queries and the stalled candidates go out together,
//     slowest first, without waiting for Observe to reach them, and the node
//     half of the range queries follows once SetPlacement says where the
//     containers run. Observe asks the range queries only if every instant
//     query succeeded; when one fails they were sent for nothing, which
//     changes no answer;
//   - the restarted pods' node goes out as soon as the restart count says
//     something restarted, not after everything else.
func (p *Prom) Prefetch(namespaces []string, window time.Duration) (release func()) {
	sel := selector(namespaces)
	checks := agentSelfCheckQueries(window)
	first := append([]job{instantJob(string(SigCPUWait), agentPresentExpr)},
		instantJobs(checks, func(c selfCheck) (string, string) { return "cpu-wait self-check", c.expr })...)
	queries := append(observeQueries(sel, window), restartQueries(sel, window)...)
	rest := append(instantJobs(queries, func(q observeQuery) (string, string) { return string(q.signal), q.expr }),
		instantJob(string(SigTermReason), termReasonQuery(sel, window)))
	expr, setsExpr := attributeExprs(namespaces, window)
	rest = append(rest, instantJob(string(SigOwner), expr), instantJob(string(SigOwner), setsExpr))

	b := &batches{p: p, stop: make(chan struct{})}
	b.start(append(first, slowestFirst(rest)...)...)

	present := p.pendingCall(agentPresentExpr)
	answers := map[string]*call{}
	for _, c := range checks {
		answers[c.expr] = p.pendingCall(c.expr)
	}
	b.spawn(func() {
		if present == nil {
			return
		}
		// observeCPUWait's own test, on the same answer.
		<-present.done
		if present.err != nil || len(present.samples) == 0 || present.samples[0].value == 0 {
			return
		}
		bad, err := failingAgents(checks, func(c selfCheck) ([]sample, error) {
			a := answers[c.expr]
			if a == nil {
				return nil, errNotPending
			}
			<-a.done
			return a.samples, a.err
		})
		if err != nil {
			return
		}
		agentSel := excludeInstances(bad)
		end := p.now().Truncate(cpuWaitStep)
		start := end.Add(-window)
		chain := append(instantJobs(cpuWaitQueries(sel, agentSel, window), func(q cpuWaitQuery) (string, string) { return string(SigCPUWait), q.expr }),
			rangeJob(string(SigCPUWait), stalledCandidatesExpr(sel, agentSel), start, end, cpuWaitStep))
		b.start(slowestFirst(chain)...)
		select {
		case <-p.placedSignal():
		case <-b.stop:
			return
		}
		if len(p.placement) > 0 {
			b.start(slowestFirst(nodeRangeJobs(sel, agentSel, start, end))...)
		}
	})

	var restarts *call
	for _, q := range queries {
		if q.signal == SigRestarts {
			restarts = p.pendingCall(q.expr)
		}
	}
	b.spawn(func() {
		if restarts == nil {
			return
		}
		<-restarts.done
		if restarts.err == nil && restarted(restarts.samples) {
			b.start(instantJob(string(SigPodNode), placeRestartsExpr(namespaces, window)))
		}
	})
	return b.release
}

// batches are the batches one Prefetch starts, some of them later, from
// goroutines waiting on answers. release stops new ones, releases them all
// and waits for the goroutines.
type batches struct {
	p        *Prom
	mu       sync.Mutex
	stopped  bool
	releases []func()
	stop     chan struct{}
	wg       sync.WaitGroup
}

func (b *batches) start(jobs ...job) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.stopped {
		b.releases = append(b.releases, b.p.prefetch(jobs...))
	}
}

func (b *batches) spawn(f func()) {
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		f()
	}()
}

func (b *batches) release() {
	b.mu.Lock()
	b.stopped = true
	rs := b.releases
	b.releases = nil
	b.mu.Unlock()
	close(b.stop)
	// Releasing a batch closes every call in it, so the goroutines waiting
	// on one return.
	for _, r := range rs {
		r()
	}
	b.wg.Wait()
}

// PrefetchNodes starts ObserveNodes' queries.
func (p *Prom) PrefetchNodes(window time.Duration) (release func()) {
	qs := nodeQueries(window)
	return p.prefetch(slowestFirst(instantJobs(qs, func(q nodeQuery) (string, string) { return string(SigNodeUtil), q.expr }))...)
}

// PrefetchVMs starts ObserveVMs' queries.
func (p *Prom) PrefetchVMs(namespaces []string, window time.Duration) (release func()) {
	return p.prefetch(slowestFirst(instantJobs(vmQueries(namespaces, window), func(q vmQuery) (string, string) { return string(q.signal), q.expr }))...)
}

type notPending struct{}

func (notPending) Error() string { return "not prefetched" }

var errNotPending error = notPending{}

// pendingCall is the call a batch holds for an instant query, or nil.
func (p *Prom) pendingCall(expr string) *call {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pending[fetchKey{expr: expr}]
}
