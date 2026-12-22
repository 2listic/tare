package analyze

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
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
//
// One unknown is resolved from other containers. Exit code 255 with reason
// Unknown or ContainerStatusUnknown is what the kubelet reports when the node
// or the container runtime restarted and the container's state was lost. That
// alone is not enough: it is a node-event, and not memory, only when at least
// NodeEventWorkloads OTHER workloads with a pod on the same node restarted
// last within NodeEventWindow of it, which a container's own failure cannot
// arrange. A StartError, a ContainerCannotRun, an OOMKilled, a missing reason
// or an OOM event is never a node-event, however many workloads restarted
// with it: an OOMKill during init must never be released.

// Restart causes, as Finding.RestartCause carries them.
const (
	causeOOM       = "oom"        // OOMKilled, or an OOM event recorded
	causeClean     = "clean"      // Completed with exit code 0
	causeAppError  = "app-error"  // Error with a known exit code other than 137 or 128
	causeNodeEvent = "node-event" // exit 255, reason Unknown, and other workloads on its node restarted with it
	causeUnknown   = "unknown"    // anything else, including a missing metric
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
	// The rest of the window: the most conservative reason reported in it,
	// and 137 or 128 if any termination in it exited that way (zero if
	// none; killKnown false when that is not exported).
	worstReason string
	killExit    float64
	killKnown   bool
	// workload is the pod's namespace and workload; cohort is how many other
	// workloads with a pod on the same node restarted last within
	// NodeEventWindow of it, and nodeEvent whether that is enough (see
	// markNodeEvents).
	workload  string
	cohort    int
	nodeEvent bool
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
	rp := restartPod{pod: pod, node: node, restarts: o.Restarts, oomEvents: o.OOMEvents > 0, workload: f.Namespace + "/" + f.Workload}
	if o.Has(metrics.SigRestartAt) && o.LastRestart > 0 {
		rp.lastRestart = o.LastRestart
		f.churn.end = max(f.churn.end, o.LastRestart)
	}
	if o.Has(metrics.SigTermReason) {
		rp.reason, rp.worstReason = o.LastTermReason, o.WorstTermReason
	}
	if o.Has(metrics.SigKillExit) {
		rp.killExit, rp.killKnown = o.KillExitCode, true
	}
	if o.Has(metrics.SigExitCode) {
		rp.exitCode, rp.exitKnown = o.LastTermExitCode, true
	}
	f.churn.pods = append(f.churn.pods, rp)
}

// cause classifies the pod's restarts by its last termination, and by every
// other termination in the window: one clean exit after four init OOMs is not
// clean. An earlier memory kill makes the cause memory; an earlier reason or
// exit code that cannot rule memory out makes it unknown; an earlier Error
// before a clean exit makes it an app error at best.
func (rp restartPod) cause() string {
	clean := rp.reason == "Completed" && rp.exitKnown && rp.exitCode == 0
	switch {
	case rp.reason == "OOMKilled" || rp.worstReason == "OOMKilled" || rp.oomEvents:
		return causeOOM
	case rp.history() != "":
		return causeUnknown
	case clean && rp.worstReason != "Error":
		return causeClean
	case clean || rp.reason == "Error" && rp.exitKnown && rp.exitCode != 137 && rp.exitCode != 128:
		return causeAppError
	case rp.lostState() && rp.nodeEvent:
		return causeNodeEvent
	}
	return causeUnknown
}

// history says why the window's earlier terminations rule out releasing the
// pod, or "" when they do not: a reason that cannot rule memory out other
// than the last one, a SIGKILL or a failure to start at any time in the
// window, or no way to know whether there was one.
func (rp restartPod) history() string {
	switch {
	case rp.worstReason != "" && rp.worstReason != rp.reason && metrics.ReasonRank(rp.worstReason) < metrics.ReasonRank("Error"):
		return fmt.Sprintf("it also terminated with reason %s earlier in the window, which does not rule memory out (an OOMKill during init shows up as StartError)", rp.worstReason)
	case !rp.killKnown:
		return "whether an earlier termination in the window was a SIGKILL or a failure to start is not exported"
	case rp.killExit > 0:
		return fmt.Sprintf("a termination earlier in the window exited with code %.0f, a SIGKILL or a failure to start, which does not rule memory out", rp.killExit)
	}
	return ""
}

// lostState reports the kubelet's account of a container whose state was
// lost when the node or the container runtime restarted: exit code 255 and
// reason Unknown or ContainerStatusUnknown. Never StartError or
// ContainerCannotRun, which is how an OOMKill during init shows up, and never
// a missing reason.
func (rp restartPod) lostState() bool {
	return rp.exitKnown && rp.exitCode == 255 && (rp.reason == "Unknown" || rp.reason == "ContainerStatusUnknown")
}

// markNodeEvents counts, for every restarting pod of every finding, the other
// workloads with a pod on the same node whose last restart is within
// NodeEventWindow of its own. Replicas and other containers of the pod's own
// workload do not count: a workload restarting together is its own doing. A
// pod whose node is unknown, or ambiguous because its name ran on two nodes
// in the window, has no cohort.
func markNodeEvents(groups map[groupKey]*Finding, th Thresholds) {
	type restart struct {
		workload string
		at       float64
	}
	placed := func(rp restartPod) bool {
		return rp.node != "" && !strings.Contains(rp.node, " or ") && rp.lastRestart > 0
	}
	byNode := map[string][]restart{}
	for _, f := range groups {
		for _, rp := range f.churn.pods {
			if placed(rp) {
				byNode[rp.node] = append(byNode[rp.node], restart{rp.workload, rp.lastRestart})
			}
		}
	}
	for _, f := range groups {
		for i := range f.churn.pods {
			rp := &f.churn.pods[i]
			if !placed(*rp) {
				continue
			}
			others := map[string]bool{}
			for _, r := range byNode[rp.node] {
				if r.workload != rp.workload && math.Abs(r.at-rp.lastRestart) <= th.NodeEventWindow.Seconds() {
					others[r.workload] = true
				}
			}
			rp.cohort = len(others)
			rp.nodeEvent = rp.cohort >= th.NodeEventWorkloads
		}
	}
}

func (rp restartPod) quiet(end float64, th Thresholds) bool {
	return rp.lastRestart > 0 && end-rp.lastRestart >= th.RestartQuiet.Seconds()
}

func (rp restartPod) settled(end float64, th Thresholds) bool {
	c := rp.cause()
	return rp.quiet(end, th) && (c == causeClean || c == causeAppError || c == causeNodeEvent)
}

// churnHolds reports whether restart churn holds the container. It names the
// pod the decision is about on the finding, and when the churn is settled it
// records RESTART_CHURN_SETTLED and lets the container be sized.
func churnHolds(f *Finding, th Thresholds) bool {
	if f.Restarts < th.RestartChurn {
		return false
	}
	// Every pod that restarted decides, not only those that reached the
	// threshold: one pod with three old clean restarts must not release a
	// sibling that restarted twice in the last hour with exit 137. The
	// threshold only says the workload churns at all.
	churners := slices.Clone(f.churn.pods)
	if len(churners) == 0 {
		return true // a count with no detail: hold, as before
	}
	end := f.churn.end
	// The pod that decides: one still churning if there is any; among
	// settled ones an app error, whose memory stays held, before a clean
	// exit or a node event; then the one with most restarts, then the most
	// recent.
	slices.SortFunc(churners, func(a, b restartPod) int {
		if sa, sb := a.settled(end, th), b.settled(end, th); sa != sb {
			if sa {
				return 1
			}
			return -1
		}
		if aa, ba := a.cause() == causeAppError, b.cause() == causeAppError; aa != ba {
			if aa {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(b.restarts, a.restarts), cmp.Compare(b.lastRestart, a.lastRestart), cmp.Compare(a.pod, b.pod))
	})
	rp := churners[0]
	f.RestartPod, f.RestartNode, f.LastRestart, f.RestartCause = rp.pod, rp.node, rp.lastRestart, rp.cause()
	if !rp.settled(end, th) || f.OOMKilled {
		return true
	}
	// An app error is not a kernel OOM kill, but it is not "not memory"
	// either: a runtime enforcing its own heap exits on its own, with no OOM
	// event and no 137 (a JVM with ExitOnOutOfMemoryError exits 3, a V8 heap
	// abort 134, a Python MemoryError 1, a Go out-of-memory fatal error 2).
	// Its CPU is sized; its memory is not reduced.
	if rp.cause() == causeAppError {
		f.churnMemHeld = true
		f.Reasons = append(f.Reasons, measuredAbout(RestartChurnSettled, rp.pod, rp.restarts, float64(th.RestartChurn), Count, fmt.Sprintf(
			"%s. That is at least %s before the end of the data and the kernel did not kill it (%s), so the restarts are treated as history and its CPU is sized from its usage. Its memory is not reduced: a runtime that enforces its own heap exits on its own when it runs out, with no OOM event (a JVM with ExitOnOutOfMemoryError exits 3, a heap abort 134, a Python MemoryError 1), so this exit code does not rule memory out. If it starts restarting again, the next run holds it as RESTART_CHURN.",
			describeRestart(rp, end), age(th.RestartQuiet.Seconds()), causeText(rp, th))))
		return false
	}
	f.Reasons = append(f.Reasons, measuredAbout(RestartChurnSettled, rp.pod, rp.restarts, float64(th.RestartChurn), Count, fmt.Sprintf(
		"%s. That is at least %s before the end of the data and the cause is not memory (%s), so the restarts are treated as history and the container is sized from its usage. If it starts restarting again, the next run holds it as RESTART_CHURN.",
		describeRestart(rp, end), age(th.RestartQuiet.Seconds()), causeText(rp, th))))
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
		if rp.cause() == causeNodeEvent {
			s += " It looks like the node or its container runtime restarted: " + nodeEventText(*rp, th) + "."
		}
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
	if rp.reason != "" {
		reason = "reason " + rp.reason
	}
	exit := "an unknown exit code"
	if rp.exitKnown {
		exit = fmt.Sprintf("exit code %.0f", rp.exitCode)
	}
	return fmt.Sprintf("pod %s on %s restarted %.0f times in the window, last %s, terminating with %s and %s",
		rp.pod, node, rp.restarts, when, reason, exit)
}

func causeText(rp restartPod, th Thresholds) string {
	switch rp.cause() {
	case causeClean:
		return "it exited on its own with exit code 0"
	case causeNodeEvent:
		return "the node or its container runtime restarted: " + nodeEventText(rp, th)
	}
	if rp.reason == "Completed" {
		return "it last exited on its own with exit code 0, and earlier in the window with reason Error, never a SIGKILL (137) or a failure to start (128)"
	}
	return fmt.Sprintf("it exited on its own with exit code %.0f, not a SIGKILL (137) or a failure to start (128)", rp.exitCode)
}

// nodeEventText is the evidence for a node-event: what the kubelet reported,
// and how many other workloads on the node restarted with it.
func nodeEventText(rp restartPod, th Thresholds) string {
	others := "workloads"
	if rp.cohort == 1 {
		others = "workload"
	}
	return fmt.Sprintf("exit code 255 with reason %s is what the kubelet reports when a container's state was lost, and %d other %s with a pod on node %s restarted within %s of it",
		rp.reason, rp.cohort, others, rp.node, age(th.NodeEventWindow.Seconds()))
}

func unknownWhy(rp restartPod) string {
	switch {
	case rp.reason == "":
		return "the termination reason is not exported"
	case !rp.exitKnown:
		return "the exit code is not exported"
	case rp.exitCode == 137:
		return "exit code 137 without an OOM event is a SIGKILL: an OOM kill or a probe kill, tare cannot tell which"
	case rp.exitCode == 128 || rp.reason == "StartError" || rp.reason == "ContainerCannotRun":
		return "the container failed to start, which is how an OOMKill during init shows up"
	case rp.history() != "":
		return rp.history()
	case rp.lostState():
		return fmt.Sprintf("exit code 255 with reason %s is what the kubelet reports when a container's state was lost; the node or container runtime may have restarted, but tare could not confirm it from other workloads on that node", rp.reason)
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
