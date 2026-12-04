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
			switch {
			case strings.Contains(expr, `reason="Error"`):
				return vector("app", lastRestart), 200
			case strings.Contains(expr, `reason="OOMKilled"`):
				return vector("app", lastRestart-86400), 200
			}
			// Never terminated this way: the fallback series reads zero.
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

	var at, reasons, exit int
	for _, e := range f.seen {
		switch {
		case strings.Contains(e, "changes(kube_pod_container_status_restarts_total"):
			at++
		case strings.Contains(e, "kube_pod_container_status_last_terminated_reason"):
			reasons++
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
	if at != 1 || reasons == 0 || exit != 1 {
		t.Errorf("want one restart-time, at least one reason and one exit-code query; got %d, %d, %d", at, reasons, exit)
	}
}
