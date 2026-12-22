package analyze_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/2listic/tare/internal/analyze"
	"github.com/2listic/tare/internal/discover"
	"github.com/2listic/tare/internal/metrics"
)

// Issue #20: every container with RestartChurn restarts in the window was held
// as UNVERIFIED with only the count as explanation. A burst of restarts days
// ago with a known, non-memory cause is not a crash loop now, and such a
// container is sized like any other. Everything else is held as before, and
// the hold says which pod, on which node, why and when.

const churnEnd = 1_780_000_000.0 // the data's own clock: the last sample seen

// churnContainer is over-allocated, so a released container is WASTE and a
// held one must not have its memory reduced.
func churnContainer() discover.Container {
	c := container("Burstable", 2000, 4000, 4*gib, 8*gib)
	c.Node = "node-a"
	return c
}

// churnObs is a container that restarted five times, the last one ago before
// the end of the data, terminated for reason with exit code exit. An empty
// reason leaves the reason metric unmeasured; exit < 0 leaves the exit code
// unmeasured.
func churnObs(ago time.Duration, reason string, exit float64) metrics.Observation {
	o := metrics.Observation{
		CPUUsageP95: 0.1, CPUUsageMax: 0.2, CPUSteadyMax: 0.2,
		MemWorkingSet: 500 * mib, MemP95: 480 * mib,
		Restarts:  5,
		FirstSeen: churnEnd - window.Seconds(), LastSeen: churnEnd,
	}
	o.LastRestart = churnEnd - ago.Seconds()
	o.Mark(metrics.SigRestartAt)
	if reason != "" {
		o.LastTermReason, o.WorstTermReason = reason, reason
		o.LastTermAt = o.LastRestart
		o.Mark(metrics.SigTermReason)
	}
	if exit >= 0 {
		o.LastTermExitCode = exit
		o.Mark(metrics.SigExitCode)
		// Every termination in the window was this one.
		if exit == 137 || exit == 128 {
			o.KillExitCode = exit
		}
		o.Mark(metrics.SigKillExit)
	}
	return o
}

func reasonWith(f analyze.Finding, code analyze.Code) (analyze.Reason, bool) {
	for _, r := range f.Reasons {
		if r.Code == code {
			return r, true
		}
	}
	return analyze.Reason{}, false
}

func TestSettledChurnWithKnownNonMemoryCauseIsSized(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason string
		exit   float64
	}{
		{"clean exit", "Completed", 0},
		{"application error", "Error", 1},
		{"SIGTERM", "Error", 143},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := runOne(t, churnContainer(), churnObs(96*time.Hour, tc.reason, tc.exit), analyze.Cluster{})
			if f.Verdict == analyze.Unverified {
				t.Errorf("verdict UNVERIFIED: restarts four days ago with a known non-memory cause are not a crash loop now; reasons: %v",
					analyze.ReasonTexts(f.Reasons))
			}
			if f.Has(analyze.RestartChurn) {
				t.Errorf("settled churn still held as RESTART_CHURN")
			}
			r, ok := reasonWith(f, analyze.RestartChurnSettled)
			if !ok {
				t.Fatalf("no RESTART_CHURN_SETTLED reason telling the reader why the restarts were set aside: %v", f.Reasons)
			}
			for _, want := range []string{"app-7c9d-x2k", "node-a", tc.reason, fmt.Sprintf("exit code %.0f", tc.exit), "4d ago"} {
				if !strings.Contains(r.Text, want) {
					t.Errorf("settled reason does not name %q: %s", want, r.Text)
				}
			}
		})
	}
}

// An app error is not a kernel OOM kill, but a runtime that enforces its own
// heap exits on its own when it runs out: a JVM with ExitOnOutOfMemoryError
// exits 3, a V8 heap abort 134, a Python MemoryError 1, a Go out-of-memory
// fatal error 2. Settled, such churn releases CPU to be sized and never
// reduces memory, which was sized from usage the crashes cut short. A clean
// exit is the control: its memory is reduced, so the hold is what differs.
func TestSettledAppErrorNeverReducesMemory(t *testing.T) {
	c := churnContainer()
	for _, exit := range []float64{1, 2, 3, 134, 143} {
		t.Run(fmt.Sprintf("exit %.0f", exit), func(t *testing.T) {
			f := runOne(t, c, churnObs(96*time.Hour, "Error", exit), analyze.Cluster{})
			if f.Verdict == analyze.Unverified || f.Has(analyze.RestartChurn) {
				t.Fatalf("verdict %s: settled churn should still be released for CPU: %v", f.Verdict, analyze.ReasonTexts(f.Reasons))
			}
			if f.RecMem < c.MemRequest || f.RecMemLimit < c.MemLimit {
				t.Errorf("memory reduced to %d/%d from %d/%d after an exit that does not rule memory out",
					f.RecMem, f.RecMemLimit, c.MemRequest, c.MemLimit)
			}
			if f.Has(analyze.MemUnderused) {
				t.Errorf("MEM_UNDERUSED claimed for memory tare will not reduce")
			}
			if f.RecCPU >= c.CPURequest {
				t.Errorf("CPU not sized: %dm from %dm", f.RecCPU, c.CPURequest)
			}
			r, _ := reasonWith(f, analyze.RestartChurnSettled)
			if !strings.Contains(r.Text, "memory is not reduced") {
				t.Errorf("settled reason does not say memory is held: %s", r.Text)
			}
		})
	}
	f := runOne(t, c, churnObs(96*time.Hour, "Completed", 0), analyze.Cluster{})
	if f.RecMem >= c.MemRequest {
		t.Errorf("control: a clean exit should have its memory sized, got %d from %d", f.RecMem, c.MemRequest)
	}
}

// Every case here is one tare cannot rule memory out for, or one still
// happening. Each must be held exactly as before: UNVERIFIED, and never a
// memory reduction.
func TestUnsettledChurnIsStillHeld(t *testing.T) {
	for _, tc := range []struct {
		name string
		obs  metrics.Observation
		// unknown: the cause cannot be determined, so the init-kill caveat
		// must stay.
		unknown bool
	}{
		{"recent restart with a known cause", churnObs(2*time.Hour, "Error", 1), false},
		// The slow-leaker: OOMKilled inside runc init, which kubelet reports
		// as a StartError with exit code 128 and no OOM event.
		{"init OOM as StartError", churnObs(96*time.Hour, "StartError", 128), true},
		{"exit 137 without an OOM event", churnObs(96*time.Hour, "Error", 137), true},
		{"reason metric missing", churnObs(96*time.Hour, "", 1), true},
		{"exit code missing", churnObs(96*time.Hour, "Error", -1), true},
		{"ContainerCannotRun", churnObs(96*time.Hour, "ContainerCannotRun", 128), true},
		{"OOMKilled", churnObs(96*time.Hour, "OOMKilled", 137), false},
		{"restart time unknown", func() metrics.Observation {
			o := churnObs(96*time.Hour, "Completed", 0)
			o.LastRestart = 0
			delete(o.Have, metrics.SigRestartAt)
			return o
		}(), false},
		// Only the last termination used to be classified: four init OOMs
		// (StartError, 128) and then one clean exit released as clean.
		{"clean exit after init OOMs", func() metrics.Observation {
			o := churnObs(96*time.Hour, "Completed", 0)
			o.WorstTermReason, o.KillExitCode = "StartError", 128
			return o
		}(), true},
		{"clean exit after a StartError", func() metrics.Observation {
			o := churnObs(96*time.Hour, "Completed", 0)
			o.WorstTermReason = "StartError"
			return o
		}(), true},
		{"app error after a SIGKILL", func() metrics.Observation {
			o := churnObs(96*time.Hour, "Error", 1)
			o.KillExitCode = 137
			return o
		}(), true},
		{"clean exit after a lost state", func() metrics.Observation {
			o := churnObs(96*time.Hour, "Completed", 0)
			o.WorstTermReason = "Unknown"
			return o
		}(), true},
		{"earlier kills not exported", func() metrics.Observation {
			o := churnObs(96*time.Hour, "Completed", 0)
			delete(o.Have, metrics.SigKillExit)
			return o
		}(), true},
		{"clean exit after an OOMKill", func() metrics.Observation {
			o := churnObs(96*time.Hour, "Completed", 0)
			o.WorstTermReason = "OOMKilled"
			return o
		}(), false},
		{"clean exit but an OOM event", func() metrics.Observation {
			o := churnObs(96*time.Hour, "Completed", 0)
			o.OOMEvents = 1
			return o
		}(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := runOne(t, churnContainer(), tc.obs, analyze.Cluster{})
			// An OOM event makes it SATURATED, which outranks UNVERIFIED and
			// is held all the same.
			if f.Verdict != analyze.Unverified && !(tc.obs.OOMEvents > 0 && f.Verdict == analyze.Saturated) {
				t.Errorf("verdict = %s, want UNVERIFIED", f.Verdict)
			}
			if f.Has(analyze.RestartChurnSettled) {
				t.Errorf("released as settled: %v", analyze.ReasonTexts(f.Reasons))
			}
			if f.RecMem < f.MemRequest {
				t.Errorf("recommended memory %d below the request %d: a container that kept dying for a cause tare cannot rule out must never be reduced",
					f.RecMem, f.MemRequest)
			}
			r, ok := reasonWith(f, analyze.RestartChurn)
			if !ok {
				t.Fatalf("no RESTART_CHURN reason: %v", f.Reasons)
			}
			for _, want := range []string{"app-7c9d-x2k", "node-a"} {
				if !strings.Contains(r.Text, want) {
					t.Errorf("hold does not name %q: %s", want, r.Text)
				}
			}
			if r.Subject != "app-7c9d-x2k" {
				t.Errorf("subject = %q, want the restarting pod", r.Subject)
			}
			if tc.unknown && !strings.Contains(r.Text, "never recorded as an OOM event") {
				t.Errorf("an undetermined cause must keep the init-kill caveat: %s", r.Text)
			}
		})
	}
}

// A clean exit after an Error earlier in the window is not clean: the earlier
// exit may have been a runtime's own heap limit. CPU is sized, memory is not
// reduced, and the reason says why.
func TestCleanExitAfterAnErrorIsAnAppError(t *testing.T) {
	c := churnContainer()
	o := churnObs(96*time.Hour, "Completed", 0)
	o.WorstTermReason = "Error"
	f := runOne(t, c, o, analyze.Cluster{})
	if f.Verdict == analyze.Unverified || f.Has(analyze.RestartChurn) {
		t.Fatalf("verdict %s: settled churn should be released for CPU: %v", f.Verdict, analyze.ReasonTexts(f.Reasons))
	}
	if f.RestartCause != "app-error" {
		t.Errorf("cause = %q, want app-error", f.RestartCause)
	}
	if f.RecMem < c.MemRequest {
		t.Errorf("memory reduced to %d from %d after an earlier Error", f.RecMem, c.MemRequest)
	}
	r, _ := reasonWith(f, analyze.RestartChurnSettled)
	if !strings.Contains(r.Text, "earlier in the window with reason Error") {
		t.Errorf("settled reason does not name the earlier Error: %s", r.Text)
	}
}

// The hold names what is known: pod, node, cause, exit code and how long ago.
func TestChurnHoldNamesCauseExitCodeAndAge(t *testing.T) {
	f := runOne(t, churnContainer(), churnObs(2*time.Hour, "Error", 1), analyze.Cluster{})
	r, ok := reasonWith(f, analyze.RestartChurn)
	if !ok {
		t.Fatalf("no RESTART_CHURN reason: %v", f.Reasons)
	}
	for _, want := range []string{"app-7c9d-x2k", "node-a", "Error", "exit code 1", "2h ago", "5 times"} {
		if !strings.Contains(r.Text, want) {
			t.Errorf("hold does not say %q: %s", want, r.Text)
		}
	}
	if f.RestartPod != "app-7c9d-x2k" || f.RestartNode != "node-a" {
		t.Errorf("restart pod/node = %q/%q", f.RestartPod, f.RestartNode)
	}
	if f.LastRestart != churnEnd-(2*time.Hour).Seconds() {
		t.Errorf("last restart = %v", f.LastRestart)
	}
}

// One replica settled long ago, another one crash looping now: the workload
// is held, and the hold names the one still restarting. That holds even when
// the one still restarting is below the churn threshold on its own: the
// threshold says the workload churns, not which pods may decide.
func TestOneSettledReplicaDoesNotReleaseAnother(t *testing.T) {
	for _, n := range []float64{3, 2, 1} {
		t.Run(fmt.Sprintf("%.0f recent restarts", n), func(t *testing.T) {
			f := churnReplicas(t, churnObs(96*time.Hour, "Completed", 0), 9, churnObs(30*time.Minute, "Error", 137), n)
			if f.Verdict != analyze.Unverified || f.Has(analyze.RestartChurnSettled) {
				t.Fatalf("verdict %s, reasons %v: one replica still restarting must hold the workload", f.Verdict, analyze.ReasonTexts(f.Reasons))
			}
			if f.RecMem < f.MemRequest {
				t.Errorf("memory reduced under a live crash loop")
			}
			r, _ := reasonWith(f, analyze.RestartChurn)
			if !strings.Contains(r.Text, "app-7c9d-zz9") || !strings.Contains(r.Text, "node-b") {
				t.Errorf("hold must name the replica still restarting: %s", r.Text)
			}
		})
	}
}

// Two settled replicas, one clean and one an app error: memory stays held,
// whichever has more restarts.
func TestSettledAppErrorReplicaHoldsMemory(t *testing.T) {
	f := churnReplicas(t, churnObs(96*time.Hour, "Completed", 0), 9, churnObs(96*time.Hour, "Error", 1), 1)
	if f.Verdict == analyze.Unverified {
		t.Fatalf("verdict UNVERIFIED: both replicas settled: %v", analyze.ReasonTexts(f.Reasons))
	}
	if f.RecMem < f.MemRequest {
		t.Errorf("memory reduced to %d from %d although a replica exited with an app error", f.RecMem, f.MemRequest)
	}
}

// churnReplicas runs a workload of two replicas, a on node-a and b on node-b,
// that restarted na and nb times.
func churnReplicas(t *testing.T, oa metrics.Observation, na float64, ob metrics.Observation, nb float64) analyze.Finding {
	t.Helper()
	a := churnContainer()
	b := churnContainer()
	b.Pod, b.Node = "app-7c9d-zz9", "node-b"
	oa.Restarts, ob.Restarts = na, nb
	obs := map[metrics.Key]*metrics.Observation{}
	for _, p := range []struct {
		c discover.Container
		o metrics.Observation
	}{{a, oa}, {b, ob}} {
		o := p.o
		o.Key = metrics.Key{Namespace: p.c.Namespace, Pod: p.c.Pod, Container: p.c.Name}
		o.Samples = 1024
		for _, s := range []metrics.Signal{metrics.SigCPUUsage, metrics.SigCPUPeak, metrics.SigMemory,
			metrics.SigMemP95, metrics.SigPSI, metrics.SigThrottle, metrics.SigThrottleAvg, metrics.SigOOM, metrics.SigRestarts} {
			o.Mark(s)
		}
		obs[o.Key] = &o
	}
	fs := analyze.Run([]discover.Container{a, b}, obs, window, analyze.DefaultThresholds())
	if len(fs) != 1 {
		t.Fatalf("want 1 finding, got %d", len(fs))
	}
	return fs[0]
}

// A pod that no longer exists has no live node; kube-state-metrics' node is
// used instead.
func TestDeadPodChurnNamesItsNodeFromMetrics(t *testing.T) {
	live := churnContainer()
	lo := churnObs(96*time.Hour, "Completed", 0)
	lo.Restarts = 0
	dead := churnObs(1*time.Hour, "Error", 1)
	dead.Owner = "Deployment/app"
	dead.Node = "node-gone"
	obs := map[metrics.Key]*metrics.Observation{}
	for _, p := range []struct {
		pod string
		o   metrics.Observation
	}{{live.Pod, lo}, {"app-7c9d-old", dead}} {
		o := p.o
		o.Key = metrics.Key{Namespace: live.Namespace, Pod: p.pod, Container: live.Name}
		o.Samples = 1024
		for _, s := range []metrics.Signal{metrics.SigCPUUsage, metrics.SigCPUPeak, metrics.SigMemory,
			metrics.SigMemP95, metrics.SigPSI, metrics.SigThrottle, metrics.SigThrottleAvg, metrics.SigOOM, metrics.SigRestarts} {
			o.Mark(s)
		}
		obs[o.Key] = &o
	}
	f := analyze.Run([]discover.Container{live}, obs, window, analyze.DefaultThresholds())[0]
	r, ok := reasonWith(f, analyze.RestartChurn)
	if !ok {
		t.Fatalf("no RESTART_CHURN: %v", f.Reasons)
	}
	if !strings.Contains(r.Text, "app-7c9d-old") || !strings.Contains(r.Text, "node-gone") {
		t.Errorf("hold must name the dead pod and its node: %s", r.Text)
	}
}

func TestRestartQuietDefault(t *testing.T) {
	if got := analyze.DefaultThresholds().RestartQuiet; got != 72*time.Hour {
		t.Errorf("RestartQuiet = %v, want 72h", got)
	}
}
