package metrics

import (
	"context"
	"strconv"
	"sync"
	"time"
)

// DefaultConcurrency is how many queries a run keeps in flight at once.
//
// A month-long window turns each of the report's few dozen queries into
// seconds or minutes of Prometheus work, and one after another they added up
// to the whole run (issue #19). Six is enough to overlap them without asking
// a shared Prometheus, or the API server proxy in front of it, for more than
// a single dashboard refresh does.
const DefaultConcurrency = 6

// Fetch in parallel, apply in order.
//
// Every query set here is a list whose results are applied one by one, in list
// order, and the order matters: the signal health is a list read in that
// order, the first failing required signal is the error the run reports, and
// some steps stop at the first failure. So the apply loops are left exactly as
// they were, sequential, and only the fetching moves: prefetch starts every
// request of a list on a bounded pool, and query and queryRangeSeries take a
// prefetched answer when there is one, waiting for it if it is still in
// flight. A request not in any batch is sent directly, as before.
//
// The answers are the same as a sequential run's because every request of a
// run is evaluated at one pinned time (Prom.Now) and a request's answer does
// not depend on when it was sent. A batch lives only as long as the function
// that started it: release forgets every answer. Across runs, only the final
// days of the queries daycache.go can merge exactly are kept, on disk.

// job is one request of a batch: an instant query, or a range query when step
// is set. The key is what query and queryRangeSeries look the answer up by.
type job struct {
	name string
	key  fetchKey
}

type fetchKey struct {
	expr       string
	start, end int64
	step       time.Duration
}

// call is a request's answer, ready once done is closed.
type call struct {
	done    chan struct{}
	samples []sample
	series  []rangeSeries
	err     error
}

// instantJob is an instant query of a batch, named for the progress line.
func instantJob(name, expr string) job { return job{name: name, key: fetchKey{expr: expr}} }

// rangeJob is a range query of a batch.
func rangeJob(name, expr string, start, end time.Time, step time.Duration) job {
	return job{name: name, key: fetchKey{expr: expr, start: start.Unix(), end: end.Unix(), step: step}}
}

// instantJobs makes a batch of a query list, whatever the list's type.
func instantJobs[Q any](qs []Q, of func(Q) (name, expr string)) []job {
	out := make([]job, len(qs))
	for i, q := range qs {
		out[i] = instantJob(of(q))
	}
	return out
}

func (p *Prom) concurrency() int {
	if p.Concurrency > 0 {
		return p.Concurrency
	}
	return DefaultConcurrency
}

// now is the run's evaluation time, pinned on first use.
func (p *Prom) now() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.Now.IsZero() {
		p.Now = time.Now()
	}
	return p.Now
}

// evalTime renders the pinned time the way the query API takes it.
func (p *Prom) evalTime() string {
	return strconv.FormatFloat(float64(p.now().UnixMilli())/1000, 'f', 3, 64)
}

// task is one request a worker sends. A job is one task, or one per piece
// when the per-day cache cuts it (see daycache.go).
type task struct {
	name string
	run  func(ctx context.Context)
}

// prefetch starts every job on at most p.concurrency() workers, in list order,
// and returns release, which must be called when the caller is done with the
// answers: it stops whatever has not started, cancels what is in flight, and
// waits for the workers, so a released batch leaves no request behind.
func (p *Prom) prefetch(jobs ...job) (release func()) {
	ctx, cancel := context.WithCancel(p.ctx())
	var (
		mu    sync.Mutex
		next  int
		calls []*call
		owned []job
		wg    sync.WaitGroup
	)
	p.mu.Lock()
	if p.pending == nil {
		p.pending = map[fetchKey]*call{}
	}
	for _, j := range jobs {
		// The same request twice in one run has one answer at a pinned time.
		if _, dup := p.pending[j.key]; dup {
			continue
		}
		c := &call{done: make(chan struct{})}
		p.pending[j.key] = c
		calls = append(calls, c)
		owned = append(owned, j)
	}
	p.mu.Unlock()

	var tasks []task
	for i, j := range owned {
		c := calls[i]
		if j.key.step != 0 {
			tasks = append(tasks, task{j.name, func(ctx context.Context) {
				c.series, c.err = p.rangeQuery(ctx, j.key)
				close(c.done)
			}})
			continue
		}
		if pl, ok := p.planShards(j.key.expr); ok {
			tasks = append(tasks, p.shardTasks(j.name, j.key.expr, pl, c)...)
			continue
		}
		tasks = append(tasks, task{j.name, func(ctx context.Context) {
			c.samples, c.err = p.instantQuery(ctx, j.key.expr)
			close(c.done)
		}})
	}

	total := len(tasks)
	p.progressMu.Lock()
	p.total += total
	p.progressMu.Unlock()
	for range min(p.concurrency(), total) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				i := next
				next++
				mu.Unlock()
				if i >= total {
					return
				}
				// Once released, what is left fails at once on the cancelled
				// context, and nobody reads it. A run past its deadline gets
				// the same error the direct request would have. Every task
				// runs, so every call is closed.
				t := tasks[i]
				began := time.Now()
				t.run(ctx)
				if p.Progress != nil && ctx.Err() == nil {
					p.progressMu.Lock()
					p.progressDone++
					p.Progress(p.progressDone, p.total, t.name, time.Since(began))
					p.progressMu.Unlock()
				}
			}
		}()
	}

	return func() {
		p.mu.Lock()
		for i, j := range owned {
			if p.pending[j.key] == calls[i] {
				delete(p.pending, j.key)
			}
		}
		p.mu.Unlock()
		cancel()
		wg.Wait()
	}
}

// prefetched is the batch answer for a request, if one is pending.
func (p *Prom) prefetched(k fetchKey) *call {
	p.mu.Lock()
	c := p.pending[k]
	p.mu.Unlock()
	if c != nil {
		<-c.done
	}
	return c
}

// cpuWaitRangeJobs are the range queries of the CPU wait rule: the stalled
// candidates and, when containers have nodes, the node half that nodeStates
// reads.
func (p *Prom) cpuWaitRangeJobs(candidates, sel, agentSel string, start, end time.Time) []job {
	jobs := []job{rangeJob(string(SigCPUWait), candidates, start, end, cpuWaitStep)}
	if len(p.placement) > 0 {
		for _, e := range []string{nodeQueueExpr, nodeBusyExpr, nodeMinutesExpr, waitedExpr(sel, agentSel)} {
			jobs = append(jobs, rangeJob(string(SigCPUWait)+"-node", e, start, end, cpuWaitStep))
		}
	}
	return jobs
}
