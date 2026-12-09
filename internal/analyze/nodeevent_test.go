package analyze_test

import (
	"strings"
	"testing"
	"time"

	"github.com/2listic/tare/internal/analyze"
	"github.com/2listic/tare/internal/discover"
	"github.com/2listic/tare/internal/metrics"
)

// Issue #20, follow-up. On a real cluster eight containers of different
// workloads, all on one node, were held as RESTART_CHURN with exit code 255
// and a reason that was neither OOMKilled, Error nor Completed. Exit code 255
// with reason Unknown or ContainerStatusUnknown is what the kubelet reports
// when the node or the container runtime restarted and the container's state
// was lost. Such a restart is released only when it is corroborated: at least
// NodeEventWorkloads OTHER workloads with a pod on the same node restarted
// within NodeEventWindow of it. Everything else stays held.

const eventNode = "b5df4288"

// churner is one restarting pod of a workload: its container, where it ran,
// and its observation.
type churner struct {
	workload, pod, container, node string
	obs                            metrics.Observation
	oomKilled                      bool
}

// nodeChurner is a pod of workload that restarted five times on eventNode,
// the last one ago (plus skew), terminating with reason and exit code exit.
func nodeChurner(workload, pod string, ago, skew time.Duration, reason string, exit float64) churner {
	o := churnObs(ago, reason, exit)
	o.LastRestart += skew.Seconds()
	if o.Has(metrics.SigTermReason) {
		o.LastTermAt = o.LastRestart
	}
	return churner{workload: workload, pod: pod, container: "app", node: eventNode, obs: o}
}

// runChurners analyzes every churner as a live pod and returns the findings
// by workload and container.
func runChurners(t *testing.T, cs ...churner) map[string]analyze.Finding {
	t.Helper()
	var containers []discover.Container
	obs := map[metrics.Key]*metrics.Observation{}
	for _, ch := range cs {
		c := churnContainer()
		c.Workload, c.Pod, c.Name, c.Node = ch.workload, ch.pod, ch.container, ch.node
		if ch.oomKilled {
			c.LastTermError = "OOMKilled"
		}
		containers = append(containers, c)
		o := ch.obs
		o.Key = metrics.Key{Namespace: c.Namespace, Pod: c.Pod, Container: c.Name}
		o.Samples = 1024
		for _, s := range []metrics.Signal{metrics.SigCPUUsage, metrics.SigCPUPeak, metrics.SigMemory,
			metrics.SigMemP95, metrics.SigPSI, metrics.SigThrottle, metrics.SigThrottleAvg, metrics.SigOOM, metrics.SigRestarts} {
			o.Mark(s)
		}
		obs[o.Key] = &o
	}
	out := map[string]analyze.Finding{}
	for _, f := range analyze.Run(containers, obs, window, analyze.DefaultThresholds()) {
		out[f.Workload+"/"+f.Container] = f
	}
	return out
}

// cohort is two other workloads on eventNode that restarted with reason
// Unknown or ContainerStatusUnknown and exit code 255 within a few minutes of
// ten days ago.
func cohort() []churner {
	return []churner{
		nodeChurner("Deployment/b", "b-1", 240*time.Hour, 2*time.Minute, "Unknown", 255),
		nodeChurner("StatefulSet/c", "c-0", 240*time.Hour, -4*time.Minute, "ContainerStatusUnknown", 255),
	}
}

func TestNodeEventRestartIsSettled(t *testing.T) {
	for _, reason := range []string{"Unknown", "ContainerStatusUnknown"} {
		t.Run(reason, func(t *testing.T) {
			fs := runChurners(t, append(cohort(), nodeChurner("Deployment/app", "app-7c9d-x2k", 240*time.Hour, 0, reason, 255))...)
			f, ok := fs["Deployment/app/app"]
			if !ok {
				t.Fatalf("no finding for Deployment/app: %v", fs)
			}
			if f.Verdict == analyze.Unverified || f.Has(analyze.RestartChurn) {
				t.Errorf("verdict %s: a node-wide restart ten days ago, corroborated by two other workloads, is not a crash loop; reasons: %v",
					f.Verdict, analyze.ReasonTexts(f.Reasons))
			}
			if f.RestartCause != "node-event" {
				t.Errorf("restart cause = %q, want node-event", f.RestartCause)
			}
			r, ok := reasonWith(f, analyze.RestartChurnSettled)
			if !ok {
				t.Fatalf("no RESTART_CHURN_SETTLED: %v", analyze.ReasonTexts(f.Reasons))
			}
			for _, want := range []string{"app-7c9d-x2k", "node " + eventNode, "exit code 255", reason, "node or its container runtime restarted", "2 other workloads"} {
				if !strings.Contains(r.Text, want) {
					t.Errorf("settled reason does not say %q: %s", want, r.Text)
				}
			}
			if f.RecMem >= f.MemRequest {
				t.Errorf("released container not sized: memory %d, request %d", f.RecMem, f.MemRequest)
			}
			// The cohort's own members are corroborated by the others.
			for _, k := range []string{"Deployment/b/app", "StatefulSet/c/app"} {
				if !fs[k].Has(analyze.RestartChurnSettled) {
					t.Errorf("%s not settled: %v", k, analyze.ReasonTexts(fs[k].Reasons))
				}
			}
		})
	}
}

// Every case here fails one condition of the node-event rule and must be
// held exactly as before: RESTART_CHURN, never a memory reduction.
func TestUncorroboratedNodeEventIsStillHeld(t *testing.T) {
	app := func(ago time.Duration, reason string, exit float64) churner {
		return nodeChurner("Deployment/app", "app-7c9d-x2k", ago, 0, reason, exit)
	}
	const unconfirmed = "could not confirm it from other workloads on that node"
	for _, tc := range []struct {
		name string
		cs   []churner
		want string // in the RESTART_CHURN text
	}{
		{"a single workload, no cohort",
			[]churner{app(240*time.Hour, "Unknown", 255)},
			unconfirmed},
		{"only one other workload",
			[]churner{app(240*time.Hour, "Unknown", 255), cohort()[0]},
			unconfirmed},
		{"the cohort is only replicas and containers of the same workload",
			[]churner{
				app(240*time.Hour, "Unknown", 255),
				nodeChurner("Deployment/app", "app-7c9d-y3m", 240*time.Hour, time.Minute, "Unknown", 255),
				nodeChurner("Deployment/app", "app-7c9d-z4n", 240*time.Hour, -time.Minute, "Unknown", 255),
				func() churner {
					c := nodeChurner("Deployment/app", "app-7c9d-x2k", 240*time.Hour, 0, "Unknown", 255)
					c.container = "sidecar"
					return c
				}(),
			},
			unconfirmed},
		{"the cohort restarted on another node",
			func() []churner {
				cs := cohort()
				for i := range cs {
					cs[i].node = "other-node"
				}
				return append(cs, app(240*time.Hour, "Unknown", 255))
			}(),
			unconfirmed},
		{"the cohort restarted more than ten minutes apart",
			[]churner{
				app(240*time.Hour, "Unknown", 255),
				nodeChurner("Deployment/b", "b-1", 240*time.Hour, 30*time.Minute, "Unknown", 255),
				nodeChurner("StatefulSet/c", "c-0", 240*time.Hour, -30*time.Minute, "Unknown", 255),
			},
			unconfirmed},
		// The invariant: an OOMKill during container init never gets a
		// reduction, however many workloads restarted with it.
		{"init OOM as StartError/128 in a cohort",
			append(cohort(), app(240*time.Hour, "StartError", 128)),
			"failed to start, which is how an OOMKill during init shows up"},
		{"StartError/255 in a cohort",
			append(cohort(), app(240*time.Hour, "StartError", 255)),
			"failed to start, which is how an OOMKill during init shows up"},
		{"ContainerCannotRun/255 in a cohort",
			append(cohort(), app(240*time.Hour, "ContainerCannotRun", 255)),
			"failed to start, which is how an OOMKill during init shows up"},
		{"reason metric missing in a cohort",
			append(cohort(), app(240*time.Hour, "", 255)),
			"not exported"},
		{"exit code missing in a cohort",
			append(cohort(), app(240*time.Hour, "Unknown", -1)),
			"not exported"},
		{"Unknown with exit 137 in a cohort",
			append(cohort(), app(240*time.Hour, "Unknown", 137)),
			"SIGKILL: an OOM kill or a probe kill, tare cannot tell which"},
		{"Unknown/255 in a cohort but an OOM event",
			append(cohort(), func() churner {
				c := app(240*time.Hour, "Unknown", 255)
				c.obs.OOMEvents = 1
				return c
			}()),
			"killed for memory"},
		{"Unknown/255 in a cohort but OOMKilled",
			append(cohort(), func() churner {
				c := app(240*time.Hour, "Unknown", 255)
				c.oomKilled = true
				return c
			}()),
			"OOMKilled in the window"},
		{"a cohort, but recent",
			[]churner{
				app(43*time.Hour, "Unknown", 255),
				nodeChurner("Deployment/b", "b-1", 43*time.Hour, 2*time.Minute, "Unknown", 255),
				nodeChurner("StatefulSet/c", "c-0", 43*time.Hour, -4*time.Minute, "Unknown", 255),
			},
			"recent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := runChurners(t, tc.cs...)["Deployment/app/app"]
			if f.Verdict != analyze.Unverified && f.Verdict != analyze.Saturated {
				t.Errorf("verdict = %s, want UNVERIFIED", f.Verdict)
			}
			if f.Has(analyze.RestartChurnSettled) {
				t.Errorf("released as settled: %v", analyze.ReasonTexts(f.Reasons))
			}
			if f.RecMem < f.MemRequest {
				t.Errorf("recommended memory %d below the request %d", f.RecMem, f.MemRequest)
			}
			r, ok := reasonWith(f, analyze.RestartChurn)
			if !ok {
				t.Fatalf("no RESTART_CHURN reason: %v", analyze.ReasonTexts(f.Reasons))
			}
			if !strings.Contains(r.Text, tc.want) {
				t.Errorf("hold does not say %q: %s", tc.want, r.Text)
			}
		})
	}
}

// Each undetermined cause has its own explanation, and none borrows another's.
func TestUnknownCauseTextFitsTheCase(t *testing.T) {
	const (
		initOOM = "failed to start, which is how an OOMKill during init shows up"
		node    = "the node or container runtime may have restarted, but tare could not confirm it from other workloads on that node"
		sigkill = "SIGKILL: an OOM kill or a probe kill, tare cannot tell which"
		missing = "not exported"
	)
	all := []string{initOOM, node, sigkill, missing}
	for _, tc := range []struct {
		name   string
		reason string
		exit   float64
		want   string
	}{
		{"StartError/128", "StartError", 128, initOOM},
		{"128 under another reason", "Unknown", 128, initOOM},
		{"Unknown/255 alone", "Unknown", 255, node},
		{"ContainerStatusUnknown/255 alone", "ContainerStatusUnknown", 255, node},
		{"Error/137", "Error", 137, sigkill},
		{"reason missing", "", 1, missing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := runOne(t, churnContainer(), churnObs(96*time.Hour, tc.reason, tc.exit), analyze.Cluster{})
			r, ok := reasonWith(f, analyze.RestartChurn)
			if !ok {
				t.Fatalf("no RESTART_CHURN: %v", analyze.ReasonTexts(f.Reasons))
			}
			if !strings.Contains(r.Text, tc.want) {
				t.Errorf("hold does not say %q: %s", tc.want, r.Text)
			}
			for _, other := range all {
				if other != tc.want && strings.Contains(r.Text, other) {
					t.Errorf("hold borrows another case's explanation %q: %s", other, r.Text)
				}
			}
			if tc.exit == 255 && strings.Contains(r.Text, "failed to start") {
				t.Errorf("exit code 255 is not a failure to start: %s", r.Text)
			}
		})
	}
}

func TestNodeEventDefaults(t *testing.T) {
	th := analyze.DefaultThresholds()
	if th.NodeEventWindow != 10*time.Minute {
		t.Errorf("NodeEventWindow = %v, want 10m", th.NodeEventWindow)
	}
	if th.NodeEventWorkloads != 2 {
		t.Errorf("NodeEventWorkloads = %v, want 2", th.NodeEventWorkloads)
	}
}
