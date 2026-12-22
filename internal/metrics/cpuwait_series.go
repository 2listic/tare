package metrics

import (
	"fmt"
	"time"
)

// The CPU wait rule from three range queries (issue #19).
//
// Every number the rule needs is a reduction of three per-container series at
// the 5-minute steps of the window: the agent's wait W and run R, and the
// kubelet's usage U (cpuWaitExprs). In PromQL each reduction is a query of its
// own, and Prometheus shares nothing between queries, nor between the copies
// of one expression inside a query: the rule's eight queries evaluated W ten
// times, U seven, each at every step of the window, and on a month-long
// window they were most of the run's Prometheus work. So W, R and U are asked
// once each, as range queries at the rule's step, and the reductions are done
// here. Only the mean is still asked of Prometheus: its avg_over_time sums
// with a compensation whose details have changed between versions, and a
// mean that differs in the last bit is a different answer.
//
// The answers are the ones the PromQL would give, bit for bit: the same points
// (the range query of cpuWaitRange evaluates W, R and U at the same instants
// as a [window:5m] subquery at the pinned time, plus at most one), the same
// float64 values (the API writes the shortest representation that parses
// back to the same float), the same arithmetic in the same order, and PromQL's
// own quantile. cpuwait_series_test.go checks them against answers recorded
// from a real Prometheus. Two limits of that: a NaN W, R or U is dropped by
// the decoding, where PromQL would count it (a counter's rate is never NaN),
// and a Prometheus before 3.0 also counts a subquery's point at exactly
// eval-window, which exists only when eval-window is on a 5-minute boundary
// to the millisecond.
//
// What each PromQL query was, in W, R and U, with busy = (U > slowdownMinUsage)
// and slowdown = W / busy:
//
//	stretches          count_over_time((W and U)[w:5m])
//	normal             quantile_over_time(0.1, (slowdown and (W >= slowdownNormalMinWait))[w:5m])
//	coverage           quantile_over_time(0.5, (R / busy)[w:5m])
//	first, last        min_over_time / max_over_time (timestamp(W and U)[w:5m])
//	stalled candidates (slowdown and (W >= slowdownIdleFloor)) or (slowdown >= slowdownCeiling), range query
//	waited             W >= slowdownIdleFloor, range query

// cpuWaitRange is the span of the CPU wait rule's range queries, the same for
// every one of them and for their prefetch.
//
// A [window:5m] subquery evaluated at now is evaluated at the multiples of 5m
// since the Unix epoch in (now-window, now]: Prometheus aligns a subquery's
// steps to the absolute grid of its step, not to its range, and since 3.0 the
// range is open on the left. A range query is evaluated at start, start+5m,
// and so on up to end, so it lands on the same grid only when start is on it.
// end is the last 5-minute boundary at or before now, and start the first at
// or after end-window: for a window that is a whole number of 5 minutes that
// is end-window itself, and for one that is not (7m, 1h3m) the range would
// otherwise be evaluated between the subquery's instants and share none of
// them. Either way the range holds every instant of the subquery, and at most
// one before them, which reduceCPUWait leaves out of the subquery answers.
func cpuWaitRange(now time.Time, window time.Duration) (start, end time.Time) {
	// Truncate counts from the zero time, a whole number of days before the
	// epoch, so its 5-minute boundaries are the epoch's.
	end = now.Truncate(cpuWaitStep)
	start = end.Add(-window)
	if off := start.Sub(start.Truncate(cpuWaitStep)); off != 0 {
		start = start.Add(cpuWaitStep - off)
	}
	return start, end
}

// cpuWaitMeanExpr is the one CPU wait query still reduced by Prometheus.
func cpuWaitMeanExpr(sel, agentSel string, window time.Duration) string {
	wait, _, _ := cpuWaitExprs(sel, agentSel)
	return fmt.Sprintf(`max by (namespace,pod,container) (avg_over_time(%s[%s:%s]))`,
		wait, durationString(window), durationString(cpuWaitStep))
}

// cpuWaitJobs are the requests of the CPU wait rule's container half: W, R and
// U over [start, end] at the rule's step, and the mean.
func cpuWaitJobs(sel, agentSel string, window time.Duration, start, end time.Time) []job {
	wait, run, usage := cpuWaitExprs(sel, agentSel)
	name := string(SigCPUWait)
	return []job{
		rangeJob(name, wait, start, end, cpuWaitStep),
		rangeJob(name, run, start, end, cpuWaitStep),
		rangeJob(name, usage, start, end, cpuWaitStep),
		instantJob(name, cpuWaitMeanExpr(sel, agentSel, window)),
	}
}

// cpuWaitAnswers are the PromQL queries' answers, computed from W, R and U.
// The instant ones are per container, as the query would return them; a
// container the query would not return is not in the map.
type cpuWaitAnswers struct {
	stretches, normal, coverage, first, last map[Key]float64
	// candidates are the stalled candidates' slowdowns, in time order.
	candidates map[Key][]point
	// waited are the steps each container waited at least the idle floor.
	waited map[Key]map[int64]bool
}

// reduceCPUWait computes the answers. wait, run and usage are the range
// queries' points over [start, end], in time order; eval is the pinned time
// the instant queries would be evaluated at.
func reduceCPUWait(wait, run, usage map[Key][]point, eval time.Time, window time.Duration, start, end time.Time) cpuWaitAnswers {
	a := cpuWaitAnswers{
		stretches: map[Key]float64{}, normal: map[Key]float64{}, coverage: map[Key]float64{},
		first: map[Key]float64{}, last: map[Key]float64{},
		candidates: map[Key][]point{}, waited: map[Key]map[int64]bool{},
	}
	// A [window:5m] subquery at eval has the multiples of 5m in
	// (eval-window, eval]; the range query fetched them with its other points.
	evalMs := eval.UnixMilli()
	lo := evalMs - window.Milliseconds()
	inSubquery := func(t int64) bool { return t*1000 > lo && t*1000 <= evalMs }
	inRange := func(t int64) bool { return t >= start.Unix() && t <= end.Unix() }

	var xs []float64
	for k, ws := range wait {
		u := byTime(usage[k])
		var n int
		var first, last int64
		xs = xs[:0]
		var cands []point
		var waited map[int64]bool
		for _, w := range ws {
			if !inRange(w.t) {
				continue
			}
			uv, hasU := u[w.t]
			busy := hasU && uv > slowdownMinUsage
			if inSubquery(w.t) {
				if hasU { // W and U
					if n == 0 {
						first = w.t
					}
					n++
					last = w.t
				}
				if busy && w.v >= slowdownNormalMinWait {
					xs = append(xs, w.v/uv)
				}
			}
			if w.v >= slowdownIdleFloor {
				if waited == nil {
					waited = map[int64]bool{}
				}
				waited[w.t] = true
			}
			if busy {
				if s := w.v / uv; w.v >= slowdownIdleFloor || s >= slowdownCeiling {
					cands = append(cands, point{w.t, s})
				}
			}
		}
		if n > 0 {
			a.stretches[k], a.first[k], a.last[k] = float64(n), float64(first), float64(last)
		}
		if len(xs) > 0 {
			a.normal[k] = interpolatedQuantile(xs, slowdownNormalQuantile)
		}
		if cands != nil {
			a.candidates[k] = cands
		}
		if waited != nil {
			a.waited[k] = waited
		}
	}
	for k, rs := range run {
		u := byTime(usage[k])
		xs = xs[:0]
		for _, r := range rs {
			if uv, ok := u[r.t]; ok && uv > slowdownMinUsage && inRange(r.t) && inSubquery(r.t) {
				xs = append(xs, r.v/uv)
			}
		}
		if len(xs) > 0 {
			a.coverage[k] = interpolatedQuantile(xs, 0.5)
		}
	}
	return a
}

func byTime(pts []point) map[int64]float64 {
	m := make(map[int64]float64, len(pts))
	for _, p := range pts {
		m[p.t] = p.v
	}
	return m
}
