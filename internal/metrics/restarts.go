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

// restartQueries are the restart-detail queries, in the observeQuery shape and
// already wrapped in their incarnation aggregate, for Observe to run after
// observeQueries. The termination reason is not among them: an observeQuery
// carries a value and not a label, and the reason is a label (see
// termReasonQuery).
func restartQueries(sel string, window time.Duration) []observeQuery {
	w := durationString(window)
	const step = "5m"
	restarts := fmt.Sprintf("kube_pod_container_status_restarts_total{%s}", sel)
	exit := fmt.Sprintf("kube_pod_container_status_last_terminated_exitcode{%s}", sel)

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
		expr:   fmt.Sprintf(`last_over_time(%s[%s])`, exit, w),
		signal: SigExitCode,
		assign: func(o *Observation, v float64) { o.LastTermExitCode = v },
	}, {
		// Whether any termination in the window, not only the last, exited
		// with a SIGKILL (137) or a failure to start (128): the highest of
		// the two seen, zero when neither was, and absent only when the
		// exit code is not exported. Sampled every five minutes, like the
		// reason, so a code replaced within five minutes can be missed; an
		// init OOM loop backs off past that after a few restarts.
		expr: fmt.Sprintf(`max_over_time(((%s == 137) or (%s == 128))[%s:%s]) or 0 * last_over_time(%s[%s])`,
			exit, exit, w, step, exit, w),
		signal: SigKillExit,
		assign: func(o *Observation, v float64) { o.KillExitCode = v },
	}}
	for i := range queries {
		queries[i].expr = fmt.Sprintf(`max by (namespace,pod,container) (%s)`, queries[i].expr)
	}
	return queries
}

// termReasonQuery is the last time each termination reason was reported, one
// series per container and reason, keyed by the reason label itself: Unknown
// after a node or runtime restart and StartError after an OOMKill during init
// must read differently, and a fixed list of reasons queried one by one could
// only lump them together. A reason exported but never 1 in the window falls
// back to zero, so a cluster exporting the metric does not read as missing it.
func termReasonQuery(sel string, window time.Duration) string {
	w := durationString(window)
	reason := fmt.Sprintf("kube_pod_container_status_last_terminated_reason{%s}", sel)
	return fmt.Sprintf(`max by (namespace,pod,container,reason) (max_over_time(timestamp(%s == 1)[%s:5m]) or 0 * last_over_time(%s[%s]))`,
		reason, w, reason, w)
}

// ReasonRank orders termination reasons, most conservative first:
// a memory kill, then anything that cannot rule memory out (StartError,
// ContainerCannotRun, whatever a runtime invents), then a lost container
// state, then an exit of the container's own.
func ReasonRank(r string) int {
	switch r {
	case "OOMKilled":
		return 0
	case "Unknown", "ContainerStatusUnknown":
		return 2
	case "Error":
		return 3
	case "Completed":
		return 4
	}
	return 1
}

// termReasons sets LastTermReason and LastTermAt on every observed container
// termReasonQuery answers for: the most recent reason, a tie going to the
// most conservative one. It sets WorstTermReason to the most conservative
// reason reported at any time in the window, so the history the query
// already returns is not thrown away. A container whose reasons were never 1
// in the window is measured with no reason, which is unknown, never a cause.
func (p *Prom) termReasons(sel string, window time.Duration, out map[Key]*Observation) {
	expr := termReasonQuery(sel, window)
	samples, err := p.query(expr)
	p.health = append(p.health, SignalHealth{Signal: SigTermReason, Query: expr, Err: err, Series: len(samples)})
	if err != nil {
		return
	}
	for _, s := range samples {
		o := out[keyOf(s.labels)]
		if o == nil {
			continue
		}
		o.Mark(SigTermReason)
		r := s.labels["reason"]
		if r == "" || s.value <= 0 {
			continue
		}
		if o.WorstTermReason == "" || ReasonRank(r) < ReasonRank(o.WorstTermReason) {
			o.WorstTermReason = r
		}
		if s.value < o.LastTermAt {
			continue
		}
		if s.value > o.LastTermAt || o.LastTermReason == "" || ReasonRank(r) < ReasonRank(o.LastTermReason) {
			o.LastTermAt, o.LastTermReason = s.value, r
		}
	}
}

// placeRestartsExpr is every pod's node over the window.
func placeRestartsExpr(namespaces []string, window time.Duration) string {
	sel := `node!=""`
	if ns := nsSelector(namespaces); ns != "" {
		sel = ns + "," + sel
	}
	return fmt.Sprintf(`max by (namespace,pod,node) (max_over_time(kube_pod_info{%s}[%s]))`, sel, durationString(window))
}

// restarted is whether the restart count's answer has a container that
// restarted, as Observe will read it: placeRestarts asks only then.
func restarted(samples []sample) bool {
	for _, s := range samples {
		k := keyOf(s.labels)
		if k.Pod != "" && k.Container != "" && s.value > 0 {
			return true
		}
	}
	return false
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
	expr := placeRestartsExpr(namespaces, window)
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
