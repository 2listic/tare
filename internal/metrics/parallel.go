package metrics

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultConcurrency is how many queries a run keeps in flight at once. The
// bound is the run's, not a batch's: a run starts several batches that
// overlap (see Prefetch), and with a pool each they had up to six times this
// many in flight, past the 20 a Prometheus evaluates at once by default
// (--query.max-concurrency), so the overflow queued there instead and
// --prom-concurrency 1 still sent six at a time. Every request, batched or
// not, takes one of the run's slots in get.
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
// that started it: release forgets every answer, and nothing is kept between
// runs.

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

// requestTimeout bounds one request, apart from the run's --timeout. A
// request that is never answered - a port-forward that died, a proxy that
// dropped the connection - otherwise holds its slot until the whole run gives
// up, and with it a share of every other query's concurrency. Five minutes is
// well past what a legitimate month-long query takes, and past Prometheus'
// own default --query.timeout of two, so only a request nobody is answering
// reaches it; it is still shorter than a run.
const requestTimeout = 5 * time.Minute

// get sends one request to Prometheus. It is the only place one is sent, so
// the run-wide bound holds whoever asks: a batch's worker or a direct query.
// The slot is held only while the request is out; nothing waits for another
// answer while holding one (prefetched waits before a direct query gets
// here), so slots cannot deadlock however batches overlap.
func (p *Prom) get(ctx context.Context, path string, params url.Values) ([]byte, error) {
	p.mu.Lock()
	if p.slots == nil {
		p.slots = make(chan struct{}, p.concurrency())
	}
	slots := p.slots
	p.mu.Unlock()
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-slots }()
	if began, ok := ctx.Value(beganKey{}).(*time.Time); ok && began.IsZero() {
		*began = time.Now()
	}

	rctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	body, err := p.transport.Get(rctx, path, params)
	if err != nil && ctx.Err() == nil && rctx.Err() != nil {
		// Not the run's deadline, so not deadlineHint's advice to raise
		// --timeout: the error deliberately does not wrap DeadlineExceeded.
		return nil, fmt.Errorf("%v: no answer in %s; is Prometheus, or the port-forward to it, still up?", err, requestTimeout)
	}
	return body, err
}

// beganKey carries a prefetch task's start time to get, which sets it when
// the task's first request takes a slot, so the progress line times the
// query and not its wait for a slot.
type beganKey struct{}

// task is one request a worker sends: one per job.
type task struct {
	name string
	run  func(ctx context.Context)
}

// prefetch starts every job on at most p.concurrency() workers, in list order,
// sharing the run's slots with every other batch (see get), and returns
// release, which must be called when the caller is done with the answers: it
// stops whatever has not started, cancels what is in flight, and waits for
// the workers, so a released batch leaves no request behind.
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
				var began time.Time
				t.run(context.WithValue(ctx, beganKey{}, &began))
				if began.IsZero() {
					began = time.Now()
				}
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

// nodeRangeJobs are the node half of the CPU wait rule's range queries.
func nodeRangeJobs(start, end time.Time) []job {
	var jobs []job
	for _, e := range []string{nodeQueueExpr, nodeBusyExpr, nodeMinutesExpr} {
		jobs = append(jobs, rangeJob(string(SigCPUWait)+"-node", e, start, end, cpuWaitStep))
	}
	return jobs
}

// Slowest first.
//
// A batch's workers take its jobs in list order, so a slow job late in the
// list starts when the others are nearly done and then runs alone, with the
// other workers, and the Prometheus cores they kept busy, idle until it ends.
// Sending the slowest first leaves the cheap ones to fill in at the end.
//
// cost is an estimate, from the expression alone, of how much a request asks
// of Prometheus: the steps it is evaluated at (a range query's, or its finest
// subquery's) times the series selectors evaluated at each. On a 30-day
// window it ranks the slow queries of a real cluster in their measured order;
// it does not know how many series a selector matches, so cheap queries can
// rank above each other in any order, which costs nothing.
func (j job) cost() int64 {
	steps := int64(1)
	if j.key.step > 0 {
		steps = (j.key.end-j.key.start)/int64(j.key.step/time.Second) + 1
	}
	for _, m := range subqueryRe.FindAllStringSubmatch(j.key.expr, -1) {
		r, res := promDuration(m[1]), promDuration(m[2])
		if r > 0 && res > 0 {
			steps = max(steps, int64(r/res))
		}
	}
	return steps * int64(max(1, strings.Count(j.key.expr, "{")))
}

var subqueryRe = regexp.MustCompile(`\[(\w+):(\w+)\]`)

// promDuration parses the durations durationString writes (and seconds and
// weeks); 0 for anything else.
func promDuration(s string) time.Duration {
	units := map[byte]time.Duration{'s': time.Second, 'm': time.Minute, 'h': time.Hour, 'd': 24 * time.Hour, 'w': 7 * 24 * time.Hour}
	var d time.Duration
	n := 0
	digits := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			n, digits = n*10+int(c-'0'), true
		case units[c] != 0 && digits:
			d += time.Duration(n) * units[c]
			n, digits = 0, false
		default:
			return 0
		}
	}
	if digits {
		return 0
	}
	return d
}

// slowestFirst orders jobs by cost, most expensive first; equal costs keep
// their list order.
func slowestFirst(jobs []job) []job {
	out := slices.Clone(jobs)
	slices.SortStableFunc(out, func(a, b job) int { return cmp.Compare(b.cost(), a.cost()) })
	return out
}
