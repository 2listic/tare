package metrics

import (
	"bufio"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestDayCacheAgainstRealPrometheus checks the per-day cache against real
// Prometheus servers, 2.x (closed ranges) and 3.x (left-open ranges): nine
// days of synthetic cAdvisor and kube-state-metrics series, with samples on
// every UTC midnight, are loaded with promtool, and Observe is run with the
// cache off, cold and warm. It needs Docker and is opt-in:
//
//	TARE_DOCKER_PROM=1 go test ./internal/metrics -run RealPrometheus -v
func TestDayCacheAgainstRealPrometheus(t *testing.T) {
	if os.Getenv("TARE_DOCKER_PROM") == "" {
		t.Skip("set TARE_DOCKER_PROM=1 to run against Prometheus in Docker")
	}
	dataEnd := utcMs("2023-11-15T14:37:00.000")
	data := t.TempDir()
	writeOpenMetrics(t, filepath.Join(data, "in.om"), dataEnd-9*dayMs, dataEnd)
	for _, version := range []string{"v2.53.0", "v3.5.0"} {
		t.Run(version, func(t *testing.T) {
			url := startPrometheus(t, version, data)
			for _, end := range []int64{
				dataEnd - 3*3600_000 + 123,       // mid-afternoon, with milliseconds
				utcMs("2023-11-15T00:30:00.000"), // the last day still inside the margin
				utcMs("2023-11-15T00:00:00.000"), // on a boundary
				utcMs("2023-11-14T13:05:41.517"), // another day
			} {
				dir := t.TempDir()
				run := func(cache *DayCache) (*Prom, map[Key]*Observation) {
					p := NewProm(url)
					p.Now = time.UnixMilli(end)
					p.Cache = cache
					obs, err := p.Observe([]string{"ns"}, 7*24*time.Hour)
					if err != nil {
						t.Fatal(err)
					}
					return p, obs
				}
				p0, want := run(nil)
				if len(want) < 3 {
					t.Fatalf("only %d observations: the data did not load", len(want))
				}
				for _, pass := range []string{"cold", "warm"} {
					p, got := run(&DayCache{Dir: dir})
					if !reflect.DeepEqual(got, want) {
						t.Errorf("%s at %s: observations differ:\n off: %s\n on:  %s",
							pass, time.UnixMilli(end).UTC(), dumpObs(want), dumpObs(got))
					}
					if !reflect.DeepEqual(p.Health(), p0.Health()) {
						t.Errorf("%s at %s: health differs", pass, time.UnixMilli(end).UTC())
					}
				}
				// The cache was used: one file per final day of each of
				// Observe's nine shardable queries.
				if n := len(cacheFiles(t, dir)); n != 9*len(dayShards(end, 7*24*time.Hour))-9*2+9*boolInt(end%dayMs == 0) {
					t.Errorf("at %s: %d cache files", time.UnixMilli(end).UTC(), n)
				}
				if end == dataEnd-3*3600_000+123 {
					t.Logf("observations: %s", dumpObs(want))
				}
			}
		})
	}
}

// writeOpenMetrics writes three containers' series: one sampled on the
// minute, so it has a sample on every midnight; one jittered off it; one that
// restarted half way, so two incarnations share its key.
func writeOpenMetrics(t *testing.T, path string, from, to int64) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriter(f)
	r := rand.New(rand.NewPCG(3, 4))
	type ctr struct {
		pod, container, id string
		jitter             int64
		from, to           int64
		start              float64
	}
	mid := from + (to-from)/2
	ctrs := []ctr{
		{"p-0", "a", "/a", 0, from, to, float64(from/1000 - 3600)},
		{"p-1", "b", "/b", 17_300, from, to, float64(from/1000 - 3600)},
		{"p-2", "c", "/c1", 0, from, mid, float64(from/1000 - 3600)},
		{"p-2", "c", "/c2", 0, mid + 30_000, to, float64(mid/1000 + 30)},
	}
	const step = 30_000
	gauges := []string{"container_memory_working_set_bytes", "container_start_time_seconds", "kube_pod_container_status_restarts_total"}
	counters := []string{"container_cpu_usage_seconds_total", "container_pressure_cpu_waiting_seconds_total",
		"container_cpu_cfs_periods_total", "container_cpu_cfs_throttled_periods_total", "container_oom_events_total"}
	for _, metric := range append(gauges, counters...) {
		for _, c := range ctrs {
			labels := fmt.Sprintf(`namespace="ns",pod=%q,container=%q,id=%q`, c.pod, c.container, c.id)
			if metric == "kube_pod_container_status_restarts_total" {
				labels = fmt.Sprintf(`namespace="ns",pod=%q,container=%q,uid=%q`, c.pod, c.container, c.id)
			}
			var acc float64
			for ts := c.from + c.jitter; ts <= c.to; ts += step {
				var v float64
				switch metric {
				case "container_memory_working_set_bytes":
					v = 1e8 + r.Float64()*1e7
					if ts%dayMs == 0 {
						v = 5e8 // a boundary sample is the peak
					}
				case "container_start_time_seconds":
					v = c.start
				case "kube_pod_container_status_restarts_total":
					if c.id == "/c2" {
						v = 1
					}
				case "container_oom_events_total":
					if ts%dayMs == 0 {
						acc++
					}
					v = acc
				default:
					inc := r.Float64() * 0.5 * step / 1000
					if ts%dayMs == 0 || (ts-step)%dayMs == 0 {
						inc *= 6
					}
					acc += inc
					v = acc
				}
				fmt.Fprintf(w, "%s{%s} %g %d.%03d\n", metric, labels, v, ts/1000, ts%1000)
			}
		}
	}
	fmt.Fprintln(w, "# EOF")
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	f.Close()
}

func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// startPrometheus loads data/in.om into a fresh TSDB with this version's
// promtool and serves it, returning the base URL.
func startPrometheus(t *testing.T, version, data string) string {
	t.Helper()
	image := "prom/prometheus:" + version
	user := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
	tsdb := filepath.Join(data, "tsdb-"+version)
	if err := os.MkdirAll(tsdb, 0o777); err != nil {
		t.Fatal(err)
	}
	docker(t, "run", "--rm", "--user", user, "-v", data+":/data", "--entrypoint", "promtool", image,
		"tsdb", "create-blocks-from", "openmetrics", "/data/in.om", "/data/tsdb-"+version)
	id := docker(t, "run", "-d", "--rm", "--user", user, "-p", "127.0.0.1::9090", "-v", tsdb+":/prometheus", image,
		"--config.file=/etc/prometheus/prometheus.yml", "--storage.tsdb.path=/prometheus",
		"--storage.tsdb.retention.time=100y")
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", id).Run() })
	addr := docker(t, "port", id, "9090/tcp")
	addr = strings.Split(addr, "\n")[0]
	url := "http://" + addr
	deadline := time.Now().Add(60 * time.Second)
	for {
		resp, err := http.Get(url + "/-/ready")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return url
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not become ready: %v", image, err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
