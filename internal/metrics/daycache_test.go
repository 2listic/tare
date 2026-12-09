package metrics

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const dayMs = int64(24 * time.Hour / time.Millisecond)

func utcMs(s string) int64 {
	t, err := time.Parse("2006-01-02T15:04:05.000", s)
	if err != nil {
		panic(err)
	}
	return t.UnixMilli()
}

// The window (T-w, T] is cut at UTC midnights. The whole days that ended an
// hour or more before T are final; the partial piece at each end is not.
func TestDayShards(t *testing.T) {
	for _, c := range []struct {
		name   string
		end    string
		window time.Duration
		want   []shard
	}{
		{
			name: "window not day-aligned", end: "2023-11-14T22:13:20.123", window: 3 * 24 * time.Hour,
			want: []shard{
				{start: utcMs("2023-11-11T22:13:20.123"), end: utcMs("2023-11-12T00:00:00.000")},
				{start: utcMs("2023-11-12T00:00:00.000"), end: utcMs("2023-11-13T00:00:00.000"), final: true},
				{start: utcMs("2023-11-13T00:00:00.000"), end: utcMs("2023-11-14T00:00:00.000"), final: true},
				{start: utcMs("2023-11-14T00:00:00.000"), end: utcMs("2023-11-14T22:13:20.123")},
			},
		},
		{
			// T at midnight: no oldest piece, and the day that just ended is
			// within the safety margin, so it is fetched fresh.
			name: "window day-aligned", end: "2023-11-15T00:00:00.000", window: 3 * 24 * time.Hour,
			want: []shard{
				{start: utcMs("2023-11-12T00:00:00.000"), end: utcMs("2023-11-13T00:00:00.000"), final: true},
				{start: utcMs("2023-11-13T00:00:00.000"), end: utcMs("2023-11-14T00:00:00.000"), final: true},
				{start: utcMs("2023-11-14T00:00:00.000"), end: utcMs("2023-11-15T00:00:00.000")},
			},
		},
		{
			name: "last day inside the margin", end: "2023-11-15T00:30:00.000", window: 2*24*time.Hour + 12*time.Hour,
			want: []shard{
				{start: utcMs("2023-11-12T12:30:00.000"), end: utcMs("2023-11-13T00:00:00.000")},
				{start: utcMs("2023-11-13T00:00:00.000"), end: utcMs("2023-11-14T00:00:00.000"), final: true},
				{start: utcMs("2023-11-14T00:00:00.000"), end: utcMs("2023-11-15T00:30:00.000")},
			},
		},
		{
			name: "exactly one hour after midnight", end: "2023-11-15T01:00:00.000", window: 2 * 24 * time.Hour,
			want: []shard{
				{start: utcMs("2023-11-13T01:00:00.000"), end: utcMs("2023-11-14T00:00:00.000")},
				{start: utcMs("2023-11-14T00:00:00.000"), end: utcMs("2023-11-15T00:00:00.000"), final: true},
				{start: utcMs("2023-11-15T00:00:00.000"), end: utcMs("2023-11-15T01:00:00.000")},
			},
		},
		{name: "no whole final day", end: "2023-11-15T00:30:00.000", window: 30 * time.Hour},
		{name: "an hour", end: "2023-11-14T22:13:20.123", window: time.Hour},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := dayShards(utcMs(c.end), c.window)
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("got  %+v\nwant %+v", got, c.want)
			}
			if len(got) > 0 {
				// Contiguous, and covering exactly (T-w, T].
				if got[0].start != utcMs(c.end)-c.window.Milliseconds() || got[len(got)-1].end != utcMs(c.end) {
					t.Errorf("pieces do not span the window")
				}
				for i := 1; i < len(got); i++ {
					if got[i].start != got[i-1].end {
						t.Errorf("gap or overlap between pieces %d and %d", i-1, i)
					}
				}
			}
		})
	}
}

// Only max and min over a range or a subquery merge exactly, and only where
// the consumer reads one series per key. Everything else goes to Prometheus
// as it always did.
func TestShardableQueries(t *testing.T) {
	w := 14 * 24 * time.Hour
	sel := selector([]string{"ns"})
	check := func(set string, exprs []string, want []bool) {
		t.Helper()
		if len(exprs) != len(want) {
			t.Fatalf("%s: %d queries, the table has %d", set, len(exprs), len(want))
		}
		for i, e := range exprs {
			if got := shardable(e); got != want[i] {
				t.Errorf("%s[%d] shardable=%v, want %v: %s", set, i, got, want[i], e)
			}
		}
	}
	var obs []string
	for _, q := range observeQueries(sel, w) {
		obs = append(obs, q.expr)
	}
	check("observe", obs, []bool{
		false, // cpu p95: quantile
		true,  // cpu peak
		true,  // startup peak
		true,  // steady peak
		true,  // memory max
		true,  // psi max
		false, // psi avg
		false, // throttle avg: rate over the window
		true,  // throttle max
		true,  // oom max
		false, // restarts: max - min
		false, // samples: count_over_time
		true,  // first seen
		true,  // last seen
		false, // memory p95
		false, // limit trend, late hour
		false, // memory trend, late hour
		false, // memory trend, early hour
		false, // limit trend, early hour
	})
	check("cpu-wait", exprs(cpuWaitQueries(sel, "", w)), []bool{false, false, false, false, false, true}) // first: max by of min_over_time
	var vms []string
	for _, q := range vmQueries([]string{"ns"}, w) {
		vms = append(vms, q.expr)
	}
	check("vm", vms, []bool{
		false, false, false, false, false, // p95, max without an outer by, overhead, delay avg, delay max
		true, true, false, true, true, // resident, domain, samples, overhead, non-evictable
		false, false, true, // guest mem, coverage, balloon min
		false, false, false, false, false, // swap max/avg, majfault max/avg, load
		false, false, // migrations: by (namespace,name,vmi) collapses to one VMI
	})
	attr, sets := attributeExprs([]string{"ns"}, w)
	check("owner", []string{attr, sets}, []bool{false, false})
	var nodes []string
	for _, q := range nodeQueries(w) {
		nodes = append(nodes, q.expr)
	}
	check("nodes", nodes, []bool{false, false, false})

	// A shardable expression on a window too short to hold a final day.
	if shardable(fmt.Sprintf(`max by (namespace,pod,container) (max_over_time(x{%s}[1h]))`, sel)) {
		t.Error("an hour-long range is not sharded")
	}
	for _, e := range []string{
		`max by (namespace,pod,container) (min_over_time(x[14d]))`,     // ops differ
		`max by (namespace,pod,container) (max_over_time(x[14d] @ 1))`, // @
		`max by (namespace,pod,container) (max_over_time(x[14d]) or 0 * last_over_time(x[14d]))`,
		`max by (namespace,pod,container) (max_over_time(x[14d] offset 1h))`,
		`max by (namespace,pod,container) (max_over_time(a / b[14d:1m]))`,
		`max by (namespace,pod,container) (quantile_over_time(0.5, x[14d]))`,
	} {
		if shardable(e) {
			t.Errorf("sharded: %s", e)
		}
	}
}

// synthProm evaluates max/min over raw ranges and over subqueries on its own
// per-sample data, the way Prometheus does: subquery steps at absolute
// multiples of the step, the instant selector looking back five minutes, and
// ranges closed (2.x) or left-open (3.x).
type synthProm struct {
	leftOpen bool
	series   []synthSeries

	mu   sync.Mutex
	seen []string
}

type synthSeries struct {
	container string
	ts        []int64 // ms, ascending
	vs        []float64
}

var synthExpr = regexp.MustCompile(`^(max|min) by \(namespace,pod,container\) \((max|min)_over_time\((timestamp\()?m\{namespace="ns"\}\)?\[(\w+)(?::(\w+))?\]\)\)$`)

func (s *synthProm) in(t, from, to int64) bool {
	if s.leftOpen {
		return t > from && t <= to
	}
	return t >= from && t <= to
}

func promAgg(op string, acc, v float64, first bool) float64 {
	if first || math.IsNaN(acc) {
		return v
	}
	if (op == "max" && v > acc) || (op == "min" && v < acc) {
		return v
	}
	return acc
}

func (s *synthProm) eval(expr string, at int64) (map[string]float64, error) {
	m := synthExpr.FindStringSubmatch(expr)
	if m == nil {
		return nil, fmt.Errorf("synthProm cannot evaluate %s", expr)
	}
	op, inner, stamp := m[1], m[2], m[3] != ""
	rng, err := parsePromDuration(m[4])
	if err != nil {
		return nil, err
	}
	from := at - rng.Milliseconds()
	out := map[string]float64{}
	have := map[string]bool{}
	add := func(c string, v float64) {
		out[c] = promAgg(op, out[c], v, !have[c])
		have[c] = true
	}
	for _, sr := range s.series {
		var acc float64
		n := 0
		if m[5] == "" {
			for i, t := range sr.ts {
				if s.in(t, from, at) {
					acc = promAgg(inner, acc, sr.vs[i], n == 0)
					n++
				}
			}
		} else {
			st, err := parsePromDuration(m[5])
			if err != nil {
				return nil, err
			}
			step := st.Milliseconds()
			first := step * (from / step)
			if first < from || (s.leftOpen && first == from) {
				first += step
			}
			for t := first; t <= at; t += step {
				// The latest sample in the lookback window.
				i := sort.Search(len(sr.ts), func(i int) bool { return sr.ts[i] > t }) - 1
				if i < 0 || !s.in(sr.ts[i], t-5*60*1000, t) {
					continue
				}
				v := sr.vs[i]
				if stamp {
					v = float64(sr.ts[i]) / 1000
				}
				acc = promAgg(inner, acc, v, n == 0)
				n++
			}
		}
		if n > 0 {
			add(sr.container, acc)
		}
	}
	return out, nil
}

func (s *synthProm) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	expr := r.URL.Query().Get("query")
	s.mu.Lock()
	s.seen = append(s.seen, expr)
	s.mu.Unlock()
	at, err := strconv.ParseFloat(r.URL.Query().Get("time"), 64)
	if err != nil {
		http.Error(w, "no time", 400)
		return
	}
	res, err := s.eval(expr, int64(math.Round(at*1000)))
	if err != nil {
		w.WriteHeader(400)
		fmt.Fprintf(w, `{"status":"error","error":%q}`, err.Error())
		return
	}
	var result []any
	for c, v := range res {
		result = append(result, map[string]any{
			"metric": map[string]string{"namespace": "ns", "pod": "p-0", "container": c},
			"value":  []any{at, strconv.FormatFloat(v, 'f', -1, 64)},
		})
	}
	b, _ := json.Marshal(map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": result}})
	w.Write(b)
}

// synthData is sixteen days of samples every 60s, starting on a UTC midnight
// so that samples sit exactly on every day boundary. Those carry the extreme
// values, so a boundary sample counted in the wrong piece, or dropped, changes
// the answer. One series is jittered off the minute, and one carries a NaN and
// an +Inf.
func synthData(endMs int64) []synthSeries {
	r := rand.New(rand.NewPCG(1, 2))
	start := (endMs/dayMs - 16) * dayMs
	var out []synthSeries
	for _, c := range []string{"a", "a", "b", "c"} {
		s := synthSeries{container: c}
		jitter := c == "b"
		for t := start; t <= endMs+dayMs; t += 60_000 {
			ts := t
			if jitter {
				ts += int64(r.IntN(59_999))
			}
			v := r.Float64() * 100
			if ts%dayMs == 0 {
				v = 1000 + r.Float64()
				if r.IntN(2) == 0 {
					v = -1000 - r.Float64()
				}
			}
			s.ts, s.vs = append(s.ts, ts), append(s.vs, v)
		}
		if c == "c" {
			s.vs[len(s.vs)/3] = math.NaN()
			s.vs[len(s.vs)/2] = math.Inf(1)
		}
		out = append(out, s)
	}
	return out
}

func synthQueries(window time.Duration) []string {
	w := durationString(window)
	return []string{
		fmt.Sprintf(`max by (namespace,pod,container) (max_over_time(m{namespace="ns"}[%s]))`, w),
		fmt.Sprintf(`min by (namespace,pod,container) (min_over_time(m{namespace="ns"}[%s]))`, w),
		fmt.Sprintf(`max by (namespace,pod,container) (max_over_time(m{namespace="ns"}[%s:5m]))`, w),
		fmt.Sprintf(`min by (namespace,pod,container) (min_over_time(m{namespace="ns"}[%s:1m]))`, w),
		fmt.Sprintf(`min by (namespace,pod,container) (min_over_time(timestamp(m{namespace="ns"})[%s:5m]))`, w),
		fmt.Sprintf(`max by (namespace,pod,container) (max_over_time(timestamp(m{namespace="ns"})[%s:5m]))`, w),
	}
}

func asMap(ss []sample) map[string]float64 {
	out := map[string]float64{}
	for _, s := range ss {
		out[s.labels["container"]] = s.value
	}
	return out
}

// The pieces' merge is the full window's answer: for raw ranges and for
// subqueries whose steps are aligned to the epoch, for windows that are and
// are not day-aligned, under both range semantics, cold and warm.
func TestShardMergeEqualsFullWindow(t *testing.T) {
	ends := []int64{
		utcMs("2023-11-14T22:13:20.123"),
		utcMs("2023-11-15T00:00:00.000"),
		utcMs("2023-11-15T00:30:00.000"),
		utcMs("2023-11-15T01:00:00.000"),
		utcMs("2023-11-15T13:37:12.999"),
	}
	windows := []time.Duration{3 * 24 * time.Hour, 7*24*time.Hour + 5*time.Hour, 14 * 24 * time.Hour, 36 * time.Hour}
	for _, leftOpen := range []bool{false, true} {
		sp := &synthProm{leftOpen: leftOpen, series: synthData(ends[len(ends)-1])}
		srv := httptest.NewServer(sp)
		defer srv.Close()
		dir := t.TempDir()
		for _, end := range ends {
			for _, window := range windows {
				full := NewProm(srv.URL)
				full.Now = time.UnixMilli(end)
				for pass := range 2 { // cold, then warm
					cached := NewProm(srv.URL)
					cached.Now = time.UnixMilli(end)
					cached.Cache = &DayCache{Dir: dir}
					for _, e := range synthQueries(window) {
						want, err := full.query(e)
						if err != nil {
							t.Fatal(err)
						}
						got, err := cached.query(e)
						if err != nil {
							t.Fatal(err)
						}
						if !reflect.DeepEqual(asMap(got), asMap(want)) || len(got) != len(want) {
							t.Errorf("leftOpen=%v end=%s window=%s pass=%d %s:\n got  %v\n want %v",
								leftOpen, time.UnixMilli(end).UTC(), window, pass, e, asMap(got), asMap(want))
						}
					}
				}
			}
		}
		// The cache was used: day pieces were asked for, not only whole windows.
		var days int
		for _, q := range sp.seen {
			if strings.Contains(q, "[1d") {
				days++
			}
		}
		if days == 0 {
			t.Errorf("leftOpen=%v: no query was split into days", leftOpen)
		}
	}
}

// observeCached runs Observe (CPU wait included), ObserveNodes and ObserveVMs
// with the given cache, as observeAt does.
func observeCached(t *testing.T, respond func(string) (string, int), cache *DayCache, window time.Duration) (*Prom, *fakeProm, map[Key]*Observation, map[string]NodeObservation, map[VMKey]*VMObservation, error) {
	t.Helper()
	f := newFakeProm(respond)
	t.Cleanup(f.Close)
	p := New(NewHTTPTransport(f.URL))
	p.Now = time.Unix(1700003000, 123456789)
	p.Cache = cache
	p.SetPlacement(map[Key]Placement{{Namespace: "ns", Pod: "p-0", Container: "app"}: {NodeIP: "10.0.0.1"}})
	obs, err := p.Observe([]string{"ns"}, window)
	if err != nil {
		return p, f, nil, nil, nil, err
	}
	nodes, err := p.ObserveNodes([]string{"10.0.0.1"}, window)
	if err != nil {
		t.Fatal(err)
	}
	vms, err := p.ObserveVMs([]string{"ns"}, window)
	if err != nil {
		t.Fatal(err)
	}
	return p, f, obs, nodes, vms, nil
}

func cacheFixtures() map[string]func(string) (string, int) {
	failing := func(match string, next func(string) (string, int)) func(string) (string, int) {
		return func(expr string) (string, int) {
			if strings.Contains(expr, match) {
				return `{"status":"error","error":"boom"}`, 400
			}
			return next(expr)
		}
	}
	healthy := agentCluster{agent: true, normal: 0.1, stretches: 100, candidates: []float64{0.15, 0.2, 0.5, 1.3}}
	return map[string]func(string) (string, int){
		"agent":                 healthy.respond,
		"no agent, PSI":         agentCluster{psi: true}.respond,
		"no agent, no PSI":      agentCluster{}.respond,
		"optional cached fails": failing("container_oom_events_total", healthy.respond),
		"required cached fails": failing("max_over_time(container_memory_working_set_bytes", healthy.respond),
		"cpu-wait cached fails": failing("min_over_time(timestamp((sum by", healthy.respond),
		"all signals":           func(string) (string, int) { return vector("app", 1.5), 200 },
		"VMs":                   func(string) (string, int) { return vmVector(dbVMI, 2), 200 },
		"nodes":                 func(string) (string, int) { return instanceVector(map[string]float64{"10.0.0.1:9100": 0.3}), 200 },
		"one day piece fails": func(expr string) (string, int) {
			if strings.Contains(expr, "max_over_time(container_oom_events_total") && strings.Contains(expr, "[1d]") {
				return `{"status":"error","error":"one day"}`, 400
			}
			return healthy.respond(expr)
		},
	}
}

// With the cache off, cold and warm, the report's whole query path gives the
// same observations and the same health. A warm run sends only the pieces that
// are not final, and never a cached expression's whole window.
func TestCacheGivesIdenticalResults(t *testing.T) {
	window := 7 * 24 * time.Hour
	for name, respond := range cacheFixtures() {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			p0, f0, obs0, nodes0, vms0, err0 := observeCached(t, respond, nil, window)
			for _, pass := range []string{"cold", "warm"} {
				p, f, obs, nodes, vms, err := observeCached(t, respond, &DayCache{Dir: dir, Endpoint: "fake"}, window)
				if (err0 == nil) != (err == nil) || (err0 != nil && err0.Error() != err.Error()) {
					t.Fatalf("%s: errors differ: %v / %v", pass, err0, err)
				}
				if !reflect.DeepEqual(obs0, obs) {
					t.Errorf("%s: observations differ:\n off: %s\n on:  %s", pass, dumpObs(obs0), dumpObs(obs))
				}
				if !reflect.DeepEqual(nodes0, nodes) || !reflect.DeepEqual(vms0, vms) {
					t.Errorf("%s: node or VM observations differ", pass)
				}
				if !reflect.DeepEqual(p0.Health(), p.Health()) {
					t.Errorf("%s: health differs:\n off: %+v\n on:  %+v", pass, p0.Health(), p.Health())
				}
				if pass != "warm" || err != nil || name == "one day piece fails" || strings.Contains(name, "cached fails") {
					continue
				}
				sent := f.queries()
				var sharded int
				for _, q := range f0.queries() {
					if !shardable(q) {
						continue
					}
					sharded++
					if slices.Contains(sent, q) {
						t.Errorf("warm run sent a cached expression's whole window: %s", q)
					}
				}
				if sharded == 0 {
					t.Fatal("no shardable query in this fixture")
				}
				for _, q := range sent {
					if strings.Contains(q, "[1d]") || strings.Contains(q, "[1d:") {
						t.Errorf("warm run fetched a final day again: %s", q)
					}
				}
			}
		})
	}
}

func cacheFiles(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, path)
		}
		return nil
	})
	return out
}

func dayQueries(f *fakeProm) int {
	var n int
	for _, q := range f.queries() {
		if strings.Contains(q, "[1d]") || strings.Contains(q, "[1d:") {
			n++
		}
	}
	return n
}

// A corrupt entry is ignored and fetched again; --refresh reads nothing and
// rewrites everything; no cache writes nothing.
func TestCacheRobustness(t *testing.T) {
	respond := func(string) (string, int) { return vector("app", 1.5), 200 }
	window := 7 * 24 * time.Hour
	_, _, want, _, _, _ := observeCached(t, respond, nil, window)

	dir := t.TempDir()
	_, f, _, _, _, _ := observeCached(t, respond, &DayCache{Dir: dir, Endpoint: "fake"}, window)
	cold := dayQueries(f)
	files := cacheFiles(t, dir)
	if cold == 0 || len(files) != cold {
		t.Fatalf("cold run: %d day queries, %d cache files", cold, len(files))
	}

	for i, path := range files {
		garbage := []string{"", "{", `{"version":-1}`, "null"}[i%4]
		if err := os.WriteFile(path, []byte(garbage), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_, f, got, _, _, err := observeCached(t, respond, &DayCache{Dir: dir, Endpoint: "fake"}, window)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("corrupt cache changed the answer: %v %s", err, dumpObs(got))
	}
	if n := dayQueries(f); n != cold {
		t.Errorf("corrupt entries: %d day queries, want all %d fetched again", n, cold)
	}
	_, f, _, _, _, _ = observeCached(t, respond, &DayCache{Dir: dir, Endpoint: "fake"}, window)
	if n := dayQueries(f); n != 0 {
		t.Errorf("the corrupt entries were not rewritten: %d day queries on the next run", n)
	}

	_, f, got, _, _, _ = observeCached(t, respond, &DayCache{Dir: dir, Endpoint: "fake", Refresh: true}, window)
	if n := dayQueries(f); n != cold || !reflect.DeepEqual(got, want) {
		t.Errorf("refresh: %d day queries, want %d", n, cold)
	}
	if n := len(cacheFiles(t, dir)); n != cold {
		t.Errorf("refresh left %d files, want %d", n, cold)
	}

	// No cache: the queries are today's, whole-window, and nothing is written.
	_, f, _, _, _, _ = observeCached(t, respond, nil, window)
	if n := dayQueries(f); n != 0 {
		t.Errorf("without a cache %d day queries were sent", n)
	}
}

func TestCacheKey(t *testing.T) {
	c := &DayCache{Dir: "/x"}
	base := c.path("http://prom:9090", "max(a[1d])", 1, 2)
	if base != c.path("http://prom:9090", "max(a[1d])", 1, 2) {
		t.Fatal("the key is not stable")
	}
	if !strings.HasPrefix(base, "/x/") {
		t.Errorf("entry %s is not under the cache directory", base)
	}
	for name, other := range map[string]string{
		"endpoint": c.path("http://other:9090", "max(a[1d])", 1, 2),
		"expr":     c.path("http://prom:9090", `max(a{namespace="x"}[1d])`, 1, 2),
		"start":    c.path("http://prom:9090", "max(a[1d])", 0, 2),
		"end":      c.path("http://prom:9090", "max(a[1d])", 1, 3),
	} {
		if other == base {
			t.Errorf("the key ignores the %s", name)
		}
	}
	// The endpoint the cache is told about wins over the transport's name,
	// so two clusters' proxied services of the same name do not share entries.
	p := NewProm("http://prom:9090")
	p.Cache = &DayCache{Dir: "/x", Endpoint: "cluster-a"}
	q := NewProm("http://prom:9090")
	q.Cache = &DayCache{Dir: "/x", Endpoint: "cluster-b"}
	if p.cacheEndpoint() == q.cacheEndpoint() {
		t.Error("the cache endpoint ignores DayCache.Endpoint")
	}
	if d, err := DefaultCacheDir(); err == nil && filepath.Base(d) != "tare" {
		t.Errorf("default cache dir %s", d)
	}
}
