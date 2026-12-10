package main

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/2listic/tare/internal/discover"
	"github.com/2listic/tare/internal/metrics"
)

type interval struct {
	what       string
	start, end time.Time
}

type timeline struct {
	mu sync.Mutex
	is []interval
}

func (tl *timeline) add(what string, start time.Time) {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	tl.is = append(tl.is, interval{what, start, time.Now()})
}

func (tl *timeline) overlap(a, b func(string) bool) bool {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	for _, x := range tl.is {
		for _, y := range tl.is {
			if a(x.what) && b(y.what) && x.start.Before(y.end) && y.start.Before(x.end) {
				return true
			}
		}
	}
	return false
}

func (tl *timeline) count(what string) int {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	var n int
	for _, i := range tl.is {
		if i.what == what {
			n++
		}
	}
	return n
}

func is(prefix string) func(string) bool {
	return func(s string) bool { return strings.HasPrefix(s, prefix) }
}

// slowCluster is replayLab with every List taking 100ms, recorded on tl. The
// fake clientset runs reactors one at a time, so Kubernetes reads never
// overlap each other here; what is measured is their overlap with Prometheus.
func slowCluster(tl *timeline) *fake.Clientset {
	cs := replayLab()
	cs.Tracker().Add(&policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: "pdb", Namespace: "app"}})
	cs.PrependReactor("list", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		start := time.Now()
		time.Sleep(100 * time.Millisecond)
		tl.add("kube list "+a.GetResource().Resource+" "+a.GetNamespace(), start)
		return false, nil, nil
	})
	return cs
}

func slowProm(t *testing.T, tl *timeline) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		time.Sleep(80 * time.Millisecond)
		b, _ := json.Marshal(map[string]any{"status": "success", "data": map[string]any{
			"resultType": "vector",
			"result": []any{map[string]any{
				"metric": map[string]string{"namespace": "app", "pod": "web-1", "container": "app"},
				"value":  []any{1700000000, "1.5"},
			}},
		}})
		w.Write(b)
		tl.add("prom "+r.URL.Query().Get("query"), start)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func gatherOptions(promURL string) *options {
	return &options{promURL: promURL, window: 7 * 24 * time.Hour, promConcurrency: 6, timeout: time.Minute, noCache: true, all: true}
}

// Kubernetes discovery and Prometheus run at the same time: the window probe
// and the query batch start while pods are still being listed, and the reads
// only the replay and the analysis need run while Observe's batch is out.
func TestGatherOverlapsKubernetesAndPrometheus(t *testing.T) {
	tl := &timeline{}
	kc := discover.NewWithClientset(slowCluster(tl))
	srv := slowProm(t, tl)
	g, err := gather(context.Background(), kc, gatherOptions(srv.URL), nil)
	if err != nil {
		t.Fatal(err)
	}
	if g.obs == nil {
		t.Fatal("no observations")
	}
	for _, c := range []struct {
		kube string
		prom func(string) bool
	}{
		{"kube list pods ", is("prom ")},
		{"kube list horizontalpodautoscalers", is("prom ")},
		{"kube list poddisruptionbudgets", is("prom ")},
	} {
		if !tl.overlap(is(c.kube), c.prom) {
			t.Errorf("%q never overlapped a Prometheus query", c.kube)
		}
	}
}

// gather is the sequential run's reads, only overlapped: each of its parts is
// what the plain calls return.
func TestGatherMatchesTheSequentialReads(t *testing.T) {
	for _, namespaces := range [][]string{nil, {"app"}} {
		tl := &timeline{}
		srv := slowProm(t, tl)
		kc := discover.NewWithClientset(slowCluster(tl))
		g, err := gather(context.Background(), kc, gatherOptions(srv.URL), namespaces)
		if err != nil {
			t.Fatal(err)
		}
		ref := discover.NewWithClientset(slowCluster(&timeline{}))
		ctx := context.Background()
		containers, err := ref.Containers(ctx, namespaces)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(g.containers, containers) {
			t.Errorf("containers differ")
		}
		inv := ref.Nodes(ctx)
		if !reflect.DeepEqual(g.inv, inv) {
			t.Errorf("inventory differs")
		}
		if !reflect.DeepEqual(g.constraints, ref.LoadConstraints(ctx, namespaces)) {
			t.Errorf("constraints differ")
		}
		pdbs := ref.PDBs(ctx, nil)
		pods, err := ref.Pods(ctx, nil, pdbs)
		if err != nil || !reflect.DeepEqual(g.replay.pods, pods) || len(g.replay.pdbs) != len(pdbs) {
			t.Errorf("replay reads differ")
		}
		prom := metrics.NewProm(srv.URL)
		prom.Now = g.src.(*metrics.Prom).Now
		obs, err := prom.Observe(namespaces, g.window)
		if err != nil || !reflect.DeepEqual(g.obs, obs) {
			t.Errorf("observations differ")
		}
		if !reflect.DeepEqual(kc.Warnings(), ref.Warnings()) {
			t.Errorf("warnings differ: %q / %q", kc.Warnings(), ref.Warnings())
		}

		// A cluster-wide run lists every pod once and reuses it for the
		// replay; a scoped one also needs the cluster-wide list.
		if namespaces != nil && tl.count("kube list pods app") != 1 {
			t.Errorf("scoped run: %d scoped pod lists", tl.count("kube list pods app"))
		}
		if n := tl.count("kube list pods "); n != 1 {
			t.Errorf("namespaces %v: %d cluster-wide pod lists, want 1", namespaces, n)
		}
	}
}

// The first failure is the one the sequential run met first: a pod list the
// token may not do is reported even when Prometheus is also unreachable.
func TestGatherKeepsTheFirstError(t *testing.T) {
	cs := replayLab()
	cs.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, context.DeadlineExceeded
	})
	_, err := gather(context.Background(), discover.NewWithClientset(cs), gatherOptions("http://127.0.0.1:1"), nil)
	if err == nil || !strings.Contains(err.Error(), "listing pods") {
		t.Errorf("want the pod list's error, got %v", err)
	}
}

// tare keeps nothing on disk between runs: the per-day query cache was
// removed (it only sped up queries that were already fast), so its flags are
// unknown and a report leaves the user cache directory empty.
func TestNoQueryCache(t *testing.T) {
	cacheHome := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheHome)
	t.Setenv("HOME", t.TempDir())
	for _, f := range []string{"--refresh", "--no-cache"} {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		defineFlags(fs)
		if err := fs.Parse([]string{f}); err == nil {
			t.Errorf("%s is still a flag", f)
		}
	}
	for _, cmd := range []string{"report", "diff"} {
		out := helpOutput(t, cmd, "--help")
		for _, f := range []string{"  -refresh", "  -no-cache"} {
			if strings.Contains(out, f) {
				t.Errorf("%s help still lists %s", cmd, f)
			}
		}
	}

	var tl timeline
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	o := defineFlags(fs)
	if err := fs.Parse([]string{"--prometheus", slowProm(t, &tl).URL, "--window", "7d", "--all-namespaces"}); err != nil {
		t.Fatal(err)
	}
	if _, err := gather(context.Background(), discover.NewWithClientset(replayLab()), o, nil); err != nil {
		t.Fatal(err)
	}
	var files []string
	filepath.WalkDir(cacheHome, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, path)
		}
		return nil
	})
	if len(files) > 0 {
		t.Errorf("a report wrote %d files under the cache directory, e.g. %s", len(files), files[0])
	}
}
