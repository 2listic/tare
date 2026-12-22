package metrics

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// restartCluster answers like a cluster where container app of pod p-0
// restarted four times, last at lastRestart, and terminated last with
// "Error" and exit code 1 after an earlier OOMKilled. withCause false drops
// the reason and exit-code metrics, as on a kube-state-metrics too old to
// export them.
func restartCluster(lastRestart float64, withCause bool) func(string) (string, int) {
	return func(expr string) (string, int) {
		switch {
		case strings.Contains(expr, "kube_pod_info"):
			b, _ := json.Marshal(map[string]any{"status": "success", "data": map[string]any{
				"resultType": "vector",
				"result": []any{map[string]any{
					"metric": map[string]string{"namespace": "ns", "pod": "p-0", "node": "node-a"},
					"value":  []any{1700000000, "1"},
				}},
			}})
			return string(b), 200
		case strings.Contains(expr, "changes(kube_pod_container_status_restarts_total"):
			return vector("app", lastRestart), 200
		case strings.Contains(expr, "kube_pod_container_status_restarts_total"):
			return vector("app", 4), 200
		case strings.Contains(expr, "kube_pod_container_status_last_terminated_reason"):
			if !withCause {
				return emptyVector, 200
			}
			// One series per reason the container reported, the last time it
			// was 1; Completed was exported but never 1 in the window.
			return reasonVector(map[string]float64{
				"Error": lastRestart, "OOMKilled": lastRestart - 86400, "Completed": 0,
			}), 200
		case strings.Contains(expr, "== 137"):
			if !withCause {
				return emptyVector, 200
			}
			return vector("app", 0), 200
		case strings.Contains(expr, "kube_pod_container_status_last_terminated_exitcode"):
			if !withCause {
				return emptyVector, 200
			}
			return vector("app", 1), 200
		}
		return vector("app", 1), 200
	}
}

func TestRestartCauseIsRead(t *testing.T) {
	const last = 1699990000
	f := newFakeProm(restartCluster(last, true))
	defer f.Close()
	obs, err := NewProm(f.URL).Observe([]string{"ns"}, 7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	o := obs[Key{Namespace: "ns", Pod: "p-0", Container: "app"}]
	if o == nil {
		t.Fatal("no observation")
	}
	if !o.Has(SigRestartAt) || o.LastRestart != last {
		t.Errorf("last restart = %v (have %v), want %v", o.LastRestart, o.Has(SigRestartAt), float64(last))
	}
	if !o.Has(SigTermReason) || o.LastTermReason != "Error" {
		t.Errorf("termination reason = %q (have %v), want the most recent one, Error", o.LastTermReason, o.Has(SigTermReason))
	}
	if !o.Has(SigExitCode) || o.LastTermExitCode != 1 {
		t.Errorf("exit code = %v (have %v), want 1", o.LastTermExitCode, o.Has(SigExitCode))
	}
	if o.Node != "node-a" {
		t.Errorf("node = %q, want node-a from kube_pod_info", o.Node)
	}
}

// A missing metric is unknown, never a cause: no reason and no exit code.
func TestRestartCauseMissingIsUnknown(t *testing.T) {
	f := newFakeProm(restartCluster(1699990000, false))
	defer f.Close()
	p := NewProm(f.URL)
	obs, err := p.Observe([]string{"ns"}, 7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	o := obs[Key{Namespace: "ns", Pod: "p-0", Container: "app"}]
	if o.Has(SigTermReason) || o.LastTermReason != "" {
		t.Errorf("termination reason marked known without data: %q", o.LastTermReason)
	}
	if o.Has(SigExitCode) {
		t.Errorf("exit code marked known without data: %v", o.LastTermExitCode)
	}
	var reported bool
	for _, h := range p.Health() {
		if h.Signal == SigTermReason {
			reported = true
			if h.OK() || h.Required {
				t.Errorf("a missing termination reason must be reported as an optional gap: %+v", h)
			}
		}
	}
	if !reported {
		t.Error("termination reason missing from the health report")
	}
}

// The new queries follow the same rules as the rest: aggregated by
// container, namespace-scoped, sandbox excluded, balanced.
func TestRestartQueriesAreWellFormed(t *testing.T) {
	f := newFakeProm(func(string) (string, int) { return emptyVector, 200 })
	defer f.Close()
	NewProm(f.URL).Observe([]string{"ns"}, 24*time.Hour)

	var at, reasons, exit, kill int
	for _, e := range f.seen {
		switch {
		case strings.Contains(e, "changes(kube_pod_container_status_restarts_total"):
			at++
		case strings.Contains(e, "== 137"):
			kill++
			if !strings.Contains(e, "== 128") || !strings.Contains(e, "[1d:5m]") {
				t.Errorf("kill history does not cover 137 and 128 over the window: %s", e)
			}
		case strings.Contains(e, "kube_pod_container_status_last_terminated_reason"):
			reasons++
			// Keyed by reason too: the reason is read from its label.
			const by = "max by (namespace,pod,container,reason) ("
			if !strings.HasPrefix(e, by) || !strings.HasSuffix(e, ")") {
				t.Errorf("reason query not aggregated by container and reason: %s", e)
			}
			if !strings.Contains(e, `namespace=~"ns"`) || !strings.Contains(e, `container!=""`) {
				t.Errorf("not scoped: %s", e)
			}
			if !strings.Contains(e, "[1d") {
				t.Errorf("does not span the window: %s", e)
			}
			if e != termReasonQuery(selector([]string{"ns"}), 24*time.Hour) {
				t.Errorf("reason query sent is not termReasonQuery: %s", e)
			}
			continue
		case strings.Contains(e, "kube_pod_container_status_last_terminated_exitcode"):
			exit++
		case strings.Contains(e, "kube_pod_info"):
			t.Errorf("node lookup sent although nothing restarted: %s", e)
		default:
			continue
		}
		unwrapReduce(t, e)
		if !strings.Contains(e, `namespace=~"ns"`) || !strings.Contains(e, `container!=""`) {
			t.Errorf("not scoped: %s", e)
		}
		if !strings.Contains(e, "[1d") {
			t.Errorf("does not span the window: %s", e)
		}
	}
	if at != 1 || reasons != 1 || exit != 1 || kill != 1 {
		t.Errorf("want one restart-time, one reason, one exit-code and one kill-history query; got %d, %d, %d, %d", at, reasons, exit, kill)
	}
}

// reasonVector answers the reason query for container app of pod p-0: one
// series per reason label, valued at the last time that reason was 1.
func reasonVector(last map[string]float64) string {
	var result []any
	for r, v := range last {
		result = append(result, map[string]any{
			"metric": map[string]string{"namespace": "ns", "pod": "p-0", "container": "app", "reason": r},
			"value":  []any{1700000000, formatFloat(v)},
		})
	}
	b, _ := json.Marshal(map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": result}})
	return string(b)
}

// reasonCluster is restartCluster with the reason query answered by reasons
// and the exit code by exit.
func reasonCluster(last map[string]float64, exit float64) func(string) (string, int) {
	base := restartCluster(1699990000, true)
	return func(expr string) (string, int) {
		switch {
		case strings.Contains(expr, "kube_pod_container_status_last_terminated_reason"):
			return reasonVector(last), 200
		case strings.Contains(expr, "== 137"):
			return vector("app", 0), 200
		case strings.Contains(expr, "kube_pod_container_status_last_terminated_exitcode"):
			return vector("app", exit), 200
		}
		return base(expr)
	}
}

// The reason is the label kube-state-metrics reports, not a bucket: Unknown
// after a node restart and StartError after an init OOM must read
// differently.
func TestTerminationReasonIsTheRealLabel(t *testing.T) {
	const last = 1699990000
	for _, tc := range []struct {
		name string
		last map[string]float64
		want string
	}{
		{"Unknown", map[string]float64{"Unknown": last}, "Unknown"},
		{"ContainerStatusUnknown", map[string]float64{"ContainerStatusUnknown": last, "Error": last - 3600}, "ContainerStatusUnknown"},
		{"StartError", map[string]float64{"StartError": last, "Completed": 0}, "StartError"},
		{"ContainerCannotRun", map[string]float64{"ContainerCannotRun": last}, "ContainerCannotRun"},
		{"the most recent wins", map[string]float64{"Unknown": last - 86400, "Error": last}, "Error"},
		// Two reasons at one timestamp: the one that cannot rule memory
		// out wins, so a node restart never hides an init failure.
		{"a tie goes to the more conservative", map[string]float64{"Unknown": last, "StartError": last, "Error": last}, "StartError"},
		{"a tie goes to OOMKilled first", map[string]float64{"OOMKilled": last, "StartError": last}, "OOMKilled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeProm(reasonCluster(tc.last, 255))
			defer f.Close()
			obs, err := NewProm(f.URL).Observe([]string{"ns"}, 7*24*time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			o := obs[Key{Namespace: "ns", Pod: "p-0", Container: "app"}]
			if !o.Has(SigTermReason) || o.LastTermReason != tc.want {
				t.Errorf("termination reason = %q (have %v), want %q", o.LastTermReason, o.Has(SigTermReason), tc.want)
			}
			if o.LastTermAt != last {
				t.Errorf("termination time = %v, want %v", o.LastTermAt, float64(last))
			}
			if o.LastTermExitCode != 255 {
				t.Errorf("exit code = %v, want 255", o.LastTermExitCode)
			}
		})
	}
}

// A reason exported but never 1 in the window is measured and empty, never a
// cause; so is a series without a reason label.
func TestTerminationReasonNeverOneIsEmpty(t *testing.T) {
	f := newFakeProm(reasonCluster(map[string]float64{"Completed": 0, "": 1699990000}, 1))
	defer f.Close()
	obs, err := NewProm(f.URL).Observe([]string{"ns"}, 7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	o := obs[Key{Namespace: "ns", Pod: "p-0", Container: "app"}]
	if o.LastTermReason != "" {
		t.Errorf("termination reason = %q, want none", o.LastTermReason)
	}
}

// The window's history is kept, not only the last termination: the most
// conservative reason ever reported, and whether any exit was a SIGKILL or a
// failure to start.
func TestTerminationHistoryIsKept(t *testing.T) {
	const last = 1699990000
	base := reasonCluster(map[string]float64{"StartError": last - 86400, "OOMKilled": 0, "Completed": last}, 0)
	f := newFakeProm(func(expr string) (string, int) {
		if strings.Contains(expr, "== 137") {
			return vector("app", 128), 200
		}
		return base(expr)
	})
	defer f.Close()
	obs, err := NewProm(f.URL).Observe([]string{"ns"}, 7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	o := obs[Key{Namespace: "ns", Pod: "p-0", Container: "app"}]
	if o.LastTermReason != "Completed" {
		t.Errorf("last reason = %q, want Completed", o.LastTermReason)
	}
	if o.WorstTermReason != "StartError" {
		t.Errorf("worst reason = %q, want StartError: a reason never 1 (OOMKilled) is not history, an earlier one is", o.WorstTermReason)
	}
	if !o.Has(SigKillExit) || o.KillExitCode != 128 {
		t.Errorf("kill exit = %v (have %v), want 128", o.KillExitCode, o.Has(SigKillExit))
	}
}
