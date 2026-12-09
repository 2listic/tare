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
// if no agent is found. Once the agent is found present and its self-checks
// answered, the CPU wait set follows without waiting for Observe to reach it.
// release must be called when the run is done with Prometheus.
func (p *Prom) Prefetch(namespaces []string, window time.Duration) (release func()) {
	sel := selector(namespaces)
	queries := append(observeQueries(sel, window), restartQueries(sel, window)...)
	jobs := append(instantJobs(queries, func(q observeQuery) (string, string) { return string(q.signal), q.expr }),
		instantJob(string(SigTermReason), termReasonQuery(sel, window)))
	expr, setsExpr := attributeExprs(namespaces, window)
	jobs = append(jobs, instantJob(string(SigOwner), expr), instantJob(string(SigOwner), setsExpr))
	checks := agentSelfCheckQueries(window)
	jobs = append(jobs, instantJob(string(SigCPUWait), agentPresentExpr))
	jobs = append(jobs, instantJobs(checks, func(c selfCheck) (string, string) { return "cpu-wait self-check", c.expr })...)
	releaseMain := p.prefetch(jobs...)

	present := p.pendingCall(agentPresentExpr)
	answers := map[string]*call{}
	for _, c := range checks {
		answers[c.expr] = p.pendingCall(c.expr)
	}
	var (
		mu           sync.Mutex
		stopped      bool
		releaseChain func()
		wg           sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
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
		qs := cpuWaitQueries(sel, excludeInstances(bad), window)
		mu.Lock()
		defer mu.Unlock()
		if !stopped {
			releaseChain = p.prefetch(instantJobs(qs, func(q cpuWaitQuery) (string, string) { return string(SigCPUWait), q.expr })...)
		}
	}()

	return func() {
		mu.Lock()
		stopped = true
		r := releaseChain
		mu.Unlock()
		if r != nil {
			r()
		}
		releaseMain() // closes every call the chain may still wait on
		wg.Wait()
		mu.Lock()
		r, releaseChain = releaseChain, nil
		mu.Unlock()
		if r != nil {
			r()
		}
	}
}

// PrefetchNodes starts ObserveNodes' queries.
func (p *Prom) PrefetchNodes(window time.Duration) (release func()) {
	qs := nodeQueries(window)
	return p.prefetch(instantJobs(qs, func(q nodeQuery) (string, string) { return string(SigNodeUtil), q.expr })...)
}

// PrefetchVMs starts ObserveVMs' queries.
func (p *Prom) PrefetchVMs(namespaces []string, window time.Duration) (release func()) {
	return p.prefetch(instantJobs(vmQueries(namespaces, window), func(q vmQuery) (string, string) { return string(q.signal), q.expr })...)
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
