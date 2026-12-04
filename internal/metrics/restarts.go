package metrics

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// Restart detail (issue #20). A restart count alone cannot tell a crash loop
// happening now from a burst a week ago, nor a container killed for memory
// from one that exited on its own, so every restarting container used to be
// held as UNVERIFIED. These queries say when the last restart was, why the
// container last terminated and with what exit code, and on which node the
// pod ran.
//
// Every one is optional, and a missing one leaves the cause unknown. Unknown
// is never read as "not memory": a container OOMKilled during init has no OOM
// event and, on a kube-state-metrics too old to export the reason, no reason
// either.

// TermOther is the termination reason recorded for anything that is not
// OOMKilled, Error or Completed: StartError and ContainerCannotRun, which is
// how a kill during container init shows up, and whatever a runtime invents.
const TermOther = "other"

// termReasons are the termination reasons queried one by one, most
// conservative first: when two report the same timestamp, the earlier wins.
var termReasons = []string{"OOMKilled", TermOther, "Error", "Completed"}

// restartQueries are the restart-detail queries, in the observeQuery shape and
// already wrapped in their incarnation aggregate, for Observe to run after
// observeQueries.
//
// The reason is one query per reason, each the last time that reason was
// reported, because an observeQuery carries a value and not a label; the
// assign keeps the most recent. Each falls back to zero for a container that
// has a termination reason but never this one, so a cluster exporting the
// metric does not read as half-exporting it.
func restartQueries(sel string, window time.Duration) []observeQuery {
	w := durationString(window)
	const step = "5m"
	restarts := fmt.Sprintf("kube_pod_container_status_restarts_total{%s}", sel)
	reason := fmt.Sprintf("kube_pod_container_status_last_terminated_reason{%s}", sel)

	queries := []observeQuery{{
		// When the restart count last rose: the last step whose five-minute
		// window saw it change. Up to one step late, which only makes a
		// restart look more recent. Zero for a container that never
		// restarted in the window.
		expr: fmt.Sprintf(`max_over_time(timestamp(changes(%s[%s]) > 0)[%s:%s]) or 0 * last_over_time(%s[%s])`,
			restarts, step, w, step, restarts, w),
		signal: SigRestartAt,
		assign: func(o *Observation, v float64) { o.LastRestart = v },
	}, {
		expr:   fmt.Sprintf(`last_over_time(kube_pod_container_status_last_terminated_exitcode{%s}[%s])`, sel, w),
		signal: SigExitCode,
		assign: func(o *Observation, v float64) { o.LastTermExitCode = v },
	}}
	for _, r := range termReasons {
		match := fmt.Sprintf(`reason="%s"`, r)
		if r == TermOther {
			match = fmt.Sprintf(`reason!~"%s"`, strings.Join(slices.DeleteFunc(slices.Clone(termReasons),
				func(s string) bool { return s == TermOther }), "|"))
		}
		queries = append(queries, observeQuery{
			expr: fmt.Sprintf(`max_over_time(timestamp(kube_pod_container_status_last_terminated_reason{%s,%s} == 1)[%s:%s]) or 0 * last_over_time(%s[%s])`,
				sel, match, w, step, reason, w),
			signal: SigTermReason,
			assign: func(o *Observation, v float64) {
				if v > o.LastTermAt {
					o.LastTermAt, o.LastTermReason = v, r
				}
			},
		})
	}
	for i := range queries {
		queries[i].expr = fmt.Sprintf(`max by (namespace,pod,container) (%s)`, queries[i].expr)
	}
	return queries
}

// placeRestarts sets Node on every container that restarted, from
// kube-state-metrics, so a churn finding can name the node of a pod the API
// server has forgotten. Skipped when nothing restarted. A pod name reused on
// another node in the window (a StatefulSet pod rescheduled) names both.
func (p *Prom) placeRestarts(namespaces []string, window time.Duration, out map[Key]*Observation) {
	restarted := false
	for _, o := range out {
		restarted = restarted || o.Restarts > 0
	}
	if !restarted {
		return
	}
	sel := `node!=""`
	if ns := nsSelector(namespaces); ns != "" {
		sel = ns + "," + sel
	}
	expr := fmt.Sprintf(`max by (namespace,pod,node) (max_over_time(kube_pod_info{%s}[%s]))`, sel, durationString(window))
	pods, err := p.query(expr)
	p.health = append(p.health, SignalHealth{Signal: SigPodNode, Query: expr, Err: err, Series: len(pods)})
	if err != nil {
		return
	}
	nodes := map[string][]string{}
	for _, s := range pods {
		k := s.labels["namespace"] + "/" + s.labels["pod"]
		if n := s.labels["node"]; n != "" && !slices.Contains(nodes[k], n) {
			nodes[k] = append(nodes[k], n)
		}
	}
	for k, o := range out {
		if ns := nodes[k.Namespace+"/"+k.Pod]; o.Restarts > 0 && len(ns) > 0 {
			slices.Sort(ns)
			o.Node = strings.Join(ns, " or ")
			o.Mark(SigPodNode)
		}
	}
}
