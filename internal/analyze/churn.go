package analyze

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	"github.com/2listic/tare/internal/metrics"
)

// Restart churn with cause and recency (issue #20).
//
// A container that restarted RestartChurn times in the window used to be held
// as UNVERIFIED whatever the restarts were: a burst a week ago and a crash
// loop now looked the same, and so did an OOMKill and a clean exit. It is now
// released, and sized like any other container, only when every pod that
// churned restarted last at least RestartQuiet ago AND terminated for a cause
// known not to be memory. Everything else is held exactly as before.
//
// Unknown is never "not memory". tare-lab's slow-leaker was OOMKilled inside
// runc init: no OOM event, a StartError with exit code 128, and on an older
// kube-state-metrics no reason at all. A SIGKILL (137) without an OOM event
// may be the kernel or a liveness probe, and tare cannot tell which. All of
// those stay held.

// Restart causes, as Finding.RestartCause carries them.
const (
	causeOOM      = "oom"       // OOMKilled, or an OOM event recorded
	causeClean    = "clean"     // Completed with exit code 0
	causeAppError = "app-error" // Error with a known exit code other than 137 or 128
	causeUnknown  = "unknown"   // anything else, including a missing metric
)

// restartPod is one pod's restart detail.
type restartPod struct {
	pod, node   string
	restarts    float64
	lastRestart float64 // unix seconds, zero when unknown
	reason      string  // last termination reason, empty when unknown
	exitCode    float64
	exitKnown   bool
	oomEvents   bool
}

// churnEvidence is every restarting pod of a workload, and the end of the
// data: the latest sample seen in any pod, which is the clock restart age is
// measured on, so a report over old data does not call every restart old.
type churnEvidence struct {
	pods []restartPod
	end  float64
}

// foldRestart records one pod's restart detail. node is where the pod runs,
// from the API server for a live pod, from kube-state-metrics for one that is
// gone.
func foldRestart(f *Finding, o *metrics.Observation, pod, node string) {
	f.churn.end = max(f.churn.end, o.LastSeen)
	if o.Restarts <= 0 {
		return
	}
	if node == "" {
		node = o.Node
	}
	rp := restartPod{pod: pod, node: node, restarts: o.Restarts, oomEvents: o.OOMEvents > 0}
	if o.Has(metrics.SigRestartAt) && o.LastRestart > 0 {
		rp.lastRestart = o.LastRestart
		f.churn.end = max(f.churn.end, o.LastRestart)
	}
	if o.Has(metrics.SigTermReason) {
		rp.reason = o.LastTermReason
	}
	if o.Has(metrics.SigExitCode) {
		rp.exitCode, rp.exitKnown = o.LastTermExitCode, true
	}
	f.churn.pods = append(f.churn.pods, rp)
}

func (rp restartPod) cause() string {
	switch {
	case rp.reason == "OOMKilled" || rp.oomEvents:
		return causeOOM
	case rp.reason == "Completed" && rp.exitKnown && rp.exitCode == 0:
		return causeClean
	case rp.reason == "Error" && rp.exitKnown && rp.exitCode != 137 && rp.exitCode != 128:
		return causeAppError
	}
	return causeUnknown
}

func (rp restartPod) quiet(end float64, th Thresholds) bool {
	return rp.lastRestart > 0 && end-rp.lastRestart >= th.RestartQuiet.Seconds()
}

func (rp restartPod) settled(end float64, th Thresholds) bool {
	c := rp.cause()
	return rp.quiet(end, th) && (c == causeClean || c == causeAppError)
}

// churnHolds reports whether restart churn holds the container. It names the
// pod the decision is about on the finding, and when the churn is settled it
// records RESTART_CHURN_SETTLED and lets the container be sized.
func churnHolds(f *Finding, th Thresholds) bool {
	if f.Restarts < th.RestartChurn {
		return false
	}
	var churners []restartPod
	for _, rp := range f.churn.pods {
		if rp.restarts >= th.RestartChurn {
			churners = append(churners, rp)
		}
	}
	if len(churners) == 0 {
		return true // a count with no detail: hold, as before
	}
	end := f.churn.end
	// The pod that decides: one still churning if there is any, then the
	// one with most restarts, then the most recent.
	slices.SortFunc(churners, func(a, b restartPod) int {
		if sa, sb := a.settled(end, th), b.settled(end, th); sa != sb {
			if sa {
				return 1
			}
			return -1
		}
		return cmp.Or(cmp.Compare(b.restarts, a.restarts), cmp.Compare(b.lastRestart, a.lastRestart), cmp.Compare(a.pod, b.pod))
	})
	rp := churners[0]
	f.RestartPod, f.RestartNode, f.LastRestart, f.RestartCause = rp.pod, rp.node, rp.lastRestart, rp.cause()
	if !rp.settled(end, th) || f.OOMKilled {
		return true
	}
	f.Reasons = append(f.Reasons, measuredAbout(RestartChurnSettled, rp.pod, rp.restarts, float64(th.RestartChurn), Count, fmt.Sprintf(
		"%s. That is at least %s before the end of the data and the cause is not memory (%s), so the restarts are treated as history and the container is sized from its usage. If it starts restarting again, the next run holds it as RESTART_CHURN.",
		describeRestart(rp, end), age(th.RestartQuiet.Seconds()), causeText(rp))))
	return false
}

// churnHeldText is the RESTART_CHURN sentence: what restarted, where, why
// and when, and why that is not enough to size it.
func churnHeldText(f *Finding, th Thresholds) string {
	const caveat = " A kill during container init is never recorded as an OOM event, so the absence of one is not evidence that this allocation is adequate."
	const dying = ", so its usage describes a container that kept dying rather than one running at this size; no reduction is proposed."
	var rp *restartPod
	for i := range f.churn.pods {
		if f.churn.pods[i].pod == f.RestartPod {
			rp = &f.churn.pods[i]
			break
		}
	}
	if rp == nil {
		return fmt.Sprintf("container restarted %.0f times in the window", f.Restarts) + dying + caveat
	}
	s := describeRestart(*rp, f.churn.end) + dying
	switch {
	case rp.lastRestart == 0:
		s += " When it last restarted is unknown, so the loop may still be going on."
	case !rp.quiet(f.churn.end, th):
		s += " The last restart is recent, so the loop may still be going on."
	}
	switch rp.cause() {
	case causeOOM:
		s += " It was killed for memory."
	case causeUnknown:
		s += " The cause is unknown: " + unknownWhy(*rp) + "." + caveat
	default:
		if f.OOMKilled {
			s += " The container was OOMKilled in the window, so memory is not ruled out."
		}
	}
	return s
}

// describeRestart is "pod P on node N restarted R times in the window, last
// X ago, terminating with reason Y and exit code Z".
func describeRestart(rp restartPod, end float64) string {
	node := "an unknown node"
	if rp.node != "" {
		node = "node " + rp.node
	}
	when := "at an unknown time"
	if rp.lastRestart > 0 && end >= rp.lastRestart {
		when = age(end-rp.lastRestart) + " ago"
	}
	reason := "an unknown reason"
	switch rp.reason {
	case "":
	case metrics.TermOther:
		reason = "a reason other than OOMKilled, Error or Completed (such as StartError or ContainerCannotRun)"
	default:
		reason = "reason " + rp.reason
	}
	exit := "an unknown exit code"
	if rp.exitKnown {
		exit = fmt.Sprintf("exit code %.0f", rp.exitCode)
	}
	return fmt.Sprintf("pod %s on %s restarted %.0f times in the window, last %s, terminating with %s and %s",
		rp.pod, node, rp.restarts, when, reason, exit)
}

func causeText(rp restartPod) string {
	if rp.cause() == causeClean {
		return "it exited on its own with exit code 0"
	}
	return fmt.Sprintf("it exited on its own with exit code %.0f, not a SIGKILL (137) or a failure to start (128)", rp.exitCode)
}

func unknownWhy(rp restartPod) string {
	switch {
	case rp.reason == "":
		return "the termination reason is not exported"
	case !rp.exitKnown:
		return "the exit code is not exported"
	case rp.exitCode == 137:
		return "exit code 137 is a SIGKILL with no OOM event, which is the kernel or a liveness probe, and tare cannot tell which"
	case rp.exitCode == 128 || rp.reason == "StartError" || rp.reason == "ContainerCannotRun" || rp.reason == metrics.TermOther:
		return "the container failed to start, which is how an OOMKill during init shows up"
	}
	return "reason " + rp.reason + " says nothing about memory"
}

// age renders a span of seconds as 30m, 5h or 4d.
func age(sec float64) string {
	d := time.Duration(sec) * time.Second
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}
