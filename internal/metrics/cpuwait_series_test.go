package metrics

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// promqlReference is the CPU wait rule as PromQL, the queries reduceCPUWait
// replaces: what it must answer, bit for bit. Instant queries, then the two
// range queries.
func promqlReference(sel, agentSel string, window time.Duration) (instant, ranged map[string]string) {
	w, step := durationString(window), durationString(cpuWaitStep)
	wait, run, usage := cpuWaitExprs(sel, agentSel)
	busy := fmt.Sprintf(`(%s > %g)`, usage, slowdownMinUsage)
	slowdown := fmt.Sprintf(`(%s / %s)`, wait, busy)
	by := func(e string) string { return fmt.Sprintf(`max by (namespace,pod,container) (%s)`, e) }
	instant = map[string]string{
		"stretches": by(fmt.Sprintf(`count_over_time((%s and %s)[%s:%s])`, wait, usage, w, step)),
		"normal": by(fmt.Sprintf(`quantile_over_time(%g, (%s and (%s >= %g))[%s:%s])`,
			slowdownNormalQuantile, slowdown, wait, slowdownNormalMinWait, w, step)),
		"coverage": by(fmt.Sprintf(`quantile_over_time(0.5, (%s / %s)[%s:%s])`, run, busy, w, step)),
		"first":    by(fmt.Sprintf(`min_over_time(timestamp(%s and %s)[%s:%s])`, wait, usage, w, step)),
		"last":     by(fmt.Sprintf(`max_over_time(timestamp(%s and %s)[%s:%s])`, wait, usage, w, step)),
	}
	ranged = map[string]string{
		"candidates": by(fmt.Sprintf(`(%s and (%s >= %g)) or (%s >= %g)`,
			slowdown, wait, slowdownIdleFloor, slowdown, slowdownCeiling)),
		"waited": by(fmt.Sprintf(`%s >= %g`, wait, slowdownIdleFloor)),
	}
	return instant, ranged
}

// cpuWaitCase is one recorded evaluation: Prometheus' answers to W, R and U
// and to every reference query, at one pinned time.
type cpuWaitCase struct {
	Name   string                     `json:"name"`
	EvalMs int64                      `json:"eval_ms"`
	Window string                     `json:"window"`
	Series map[string]json.RawMessage `json:"series"` // wait, run, usage
	PromQL map[string]json.RawMessage `json:"promql"`
}

const cpuWaitFixture = "testdata/cpuwait-promql.json.gz"

// What the rule computes from W, R and U is what Prometheus answered to the
// PromQL queries it replaces, on data recorded from a real Prometheus (3.x):
// one day of six containers with a restart, a gap, an agent series that
// joins nothing, and values around every threshold of the rule; evaluated at
// a time with milliseconds and at one exactly on a 5-minute boundary.
func TestCPUWaitFromSeriesMatchesPromQL(t *testing.T) {
	f, err := os.Open(cpuWaitFixture)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var cases []cpuWaitCase
	if err := json.NewDecoder(z).Decode(&cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("no recorded cases")
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			window := promDuration(c.Window)
			eval := time.UnixMilli(c.EvalMs)
			start, end := cpuWaitRange(eval, window)
			var series [3]map[Key][]point
			for i, name := range []string{"wait", "run", "usage"} {
				rs, err := decodeRange(c.Series[name])
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				series[i] = byKey(rs)
			}
			a := reduceCPUWait(series[0], series[1], series[2], eval, window, start, end)
			checkAgainstPromQL(t, a, func(name string) []byte { return c.PromQL[name] }, true)
		})
	}
}

// checkAgainstPromQL compares every answer with Prometheus' own. strict:
// every answer must have something in it, or the comparison proves nothing.
func checkAgainstPromQL(t *testing.T, a cpuWaitAnswers, answer func(name string) []byte, strict bool) {
	t.Helper()
	instants := map[string]map[Key]float64{
		"stretches": a.stretches, "normal": a.normal, "coverage": a.coverage, "first": a.first, "last": a.last,
	}
	for _, name := range []string{"stretches", "normal", "coverage", "first", "last"} {
		want := decodeVectorByKey(t, answer(name))
		if strict && len(want) == 0 {
			t.Errorf("%s: Prometheus answered nothing to compare with", name)
		}
		got := instants[name]
		for k, w := range want {
			g, ok := got[k]
			if !ok {
				t.Errorf("%s %s: Prometheus %v, computed nothing", name, k.Container, w)
			} else if math.Float64bits(g) != math.Float64bits(w) {
				t.Errorf("%s %s/%s: computed %v, Prometheus %v", name, k.Pod, k.Container, g, w)
			}
		}
		for k, g := range got {
			if _, ok := want[k]; !ok {
				t.Errorf("%s %s/%s: computed %v, Prometheus nothing", name, k.Pod, k.Container, g)
			}
		}
	}
	rs, err := decodeRange(answer("candidates"))
	if err != nil {
		t.Fatal(err)
	}
	want := byKey(rs)
	if strict && len(want) == 0 {
		t.Error("candidates: Prometheus answered nothing to compare with")
	}
	for k := range bothKeys(want, a.candidates) {
		w, g := want[k], a.candidates[k]
		if !slices.EqualFunc(w, g, func(x, y point) bool { return x.t == y.t && math.Float64bits(x.v) == math.Float64bits(y.v) }) {
			t.Errorf("candidates %s/%s: computed %d points, Prometheus %d, or different values", k.Pod, k.Container, len(g), len(w))
		}
	}
	rs, err = decodeRange(answer("waited"))
	if err != nil {
		t.Fatal(err)
	}
	waited := byKey(rs)
	if strict && len(waited) == 0 {
		t.Error("waited: Prometheus answered nothing to compare with")
	}
	all := map[Key]bool{}
	for k := range waited {
		all[k] = true
	}
	for k := range a.waited {
		all[k] = true
	}
	for k := range all {
		var w []int64
		for _, p := range waited[k] {
			w = append(w, p.t)
		}
		var g []int64
		for ts := range a.waited[k] {
			g = append(g, ts)
		}
		slices.Sort(g)
		if !slices.Equal(w, g) {
			t.Errorf("waited %s/%s: computed %d steps, Prometheus %d", k.Pod, k.Container, len(g), len(w))
		}
	}
}

// writeComparison writes every answer as rows of answer, namespace, pod,
// container, time, Prometheus' value, tare's value and whether they are the
// same bits. Values are the shortest decimal that reads back to the same
// float64, so equal text means equal values; "-" is no answer. Instant
// answers have no time; candidates and waited have one row per step. Waited
// is 1 on a step that waited: Prometheus answers W there, tare keeps only
// the step.
func writeComparison(t *testing.T, path string, a cpuWaitAnswers, answer func(name string) []byte) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	num := func(v float64, ok bool) string {
		if !ok {
			return "-"
		}
		return strconv.FormatFloat(v, 'g', -1, 64)
	}
	row := func(name string, k Key, at, prom, tare string) {
		same := "yes"
		if prom != tare {
			same = "NO"
		}
		fmt.Fprintf(f, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", name, k.Namespace, k.Pod, k.Container, at, prom, tare, same)
	}
	sorted := func(keys map[Key]bool) []Key {
		out := make([]Key, 0, len(keys))
		for k := range keys {
			out = append(out, k)
		}
		slices.SortFunc(out, func(x, y Key) int {
			return strings.Compare(x.Namespace+"/"+x.Pod+"/"+x.Container, y.Namespace+"/"+y.Pod+"/"+y.Container)
		})
		return out
	}
	stamp := func(ts int64) string { return time.Unix(ts, 0).UTC().Format(time.RFC3339) }
	fmt.Fprintln(f, "answer\tnamespace\tpod\tcontainer\ttime\tprometheus\ttare\tsame")
	instants := map[string]map[Key]float64{
		"stretches": a.stretches, "normal": a.normal, "coverage": a.coverage, "first": a.first, "last": a.last,
	}
	for _, name := range []string{"stretches", "normal", "coverage", "first", "last"} {
		want, got := decodeVectorByKey(t, answer(name)), instants[name]
		for _, k := range sorted(bothKeys(want, got)) {
			w, wok := want[k]
			g, gok := got[k]
			row(name, k, "", num(w, wok), num(g, gok))
		}
	}
	for _, name := range []string{"candidates", "waited"} {
		rs, err := decodeRange(answer(name))
		if err != nil {
			t.Fatal(err)
		}
		want := byKey(rs)
		got := a.candidates
		if name == "waited" {
			got = map[Key][]point{}
			for k, steps := range a.waited {
				for ts := range steps {
					got[k] = append(got[k], point{t: ts, v: 1})
				}
			}
		}
		for _, k := range sorted(bothKeys(want, got)) {
			w, g := map[int64]float64{}, map[int64]float64{}
			var times []int64
			for _, p := range want[k] {
				w[p.t] = p.v
				if name == "waited" {
					w[p.t] = 1 // tare keeps only whether the step waited
				}
				times = append(times, p.t)
			}
			for _, p := range got[k] {
				if _, seen := w[p.t]; !seen {
					times = append(times, p.t)
				}
				g[p.t] = p.v
			}
			slices.Sort(times)
			for _, ts := range slices.Compact(times) {
				wv, wok := w[ts]
				gv, gok := g[ts]
				row(name, k, stamp(ts), num(wv, wok), num(gv, gok))
			}
		}
	}
}

func bothKeys[V any](a, b map[Key]V) map[Key]bool {
	out := map[Key]bool{}
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}

func byKey(rs []rangeSeries) map[Key][]point {
	out := map[Key][]point{}
	for _, s := range rs {
		k := keyOf(s.labels)
		out[k] = append(out[k], s.points...)
	}
	return out
}

func decodeVectorByKey(t *testing.T, body []byte) map[Key]float64 {
	t.Helper()
	var pr promResponse
	if err := json.Unmarshal(body, &pr); err != nil || pr.Status != "success" {
		t.Fatalf("instant answer: %v %s", err, truncate(string(body)))
	}
	out := map[Key]float64{}
	for _, r := range pr.Data.Result {
		s, _ := r.Value[1].(string)
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			t.Fatalf("value %q: %v", s, err)
		}
		out[keyOf(r.Metric)] = v
	}
	return out
}

// The same comparison against a live Prometheus, at the window and eval time
// a report would use. Opt-in:
//
//	TARE_TEST_PROMETHEUS=http://localhost:9090 go test ./internal/metrics -run LivePrometheus -v
//
// TARE_TEST_COMPARE=<dir> writes every value, Prometheus' next to tare's,
// to <dir>/cpuwait-compare-<eval>.tsv.
//
// TARE_TEST_WINDOW sets the window (default 30d); TARE_TEST_EVAL a comma
// separated list of eval times in Unix milliseconds (default 5 minutes ago,
// so that every series is fully ingested). TARE_RECORD_CPUWAIT=1 writes the
// answers to the fixture TestCPUWaitFromSeriesMatchesPromQL reads.
func TestCPUWaitFromSeriesMatchesLivePrometheus(t *testing.T) {
	base := os.Getenv("TARE_TEST_PROMETHEUS")
	if base == "" {
		t.Skip("TARE_TEST_PROMETHEUS not set")
	}
	window := 30 * 24 * time.Hour
	if w := os.Getenv("TARE_TEST_WINDOW"); w != "" {
		if window = promDuration(w); window == 0 {
			t.Fatalf("TARE_TEST_WINDOW %q", w)
		}
	}
	evals := []int64{time.Now().Add(-5 * time.Minute).UnixMilli()}
	if e := os.Getenv("TARE_TEST_EVAL"); e != "" {
		evals = nil
		for _, s := range strings.Split(e, ",") {
			ms, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
			if err != nil {
				t.Fatalf("TARE_TEST_EVAL %q", s)
			}
			evals = append(evals, ms)
		}
	}
	tr := NewHTTPTransport(base)
	ctx := context.Background()
	get := func(path string, params url.Values) []byte {
		body, err := tr.Get(ctx, path, params)
		if err != nil {
			t.Fatalf("%s: %v", truncate(params.Get("query")), err)
		}
		return body
	}
	var record []cpuWaitCase
	for _, ms := range evals {
		eval := time.UnixMilli(ms)
		at := strconv.FormatFloat(float64(ms)/1000, 'f', 3, 64)
		start, end := cpuWaitRange(eval, window)
		c := cpuWaitCase{Name: "eval " + at, EvalMs: ms, Window: durationString(window),
			Series: map[string]json.RawMessage{}, PromQL: map[string]json.RawMessage{}}
		p := New(tr)
		p.Now = eval
		wait, run, usage := cpuWaitExprs(selector(nil), "")
		var series [3]map[Key][]point
		for i, e := range []string{wait, run, usage} {
			k := fetchKey{expr: e, start: start.Unix(), end: end.Unix(), step: cpuWaitStep}
			rs, err := p.rangeQuery(ctx, k)
			if err != nil {
				t.Fatal(err)
			}
			series[i] = byKey(rs)
			if os.Getenv("TARE_RECORD_CPUWAIT") != "" {
				c.Series[[]string{"wait", "run", "usage"}[i]] = get("/api/v1/query_range", rangeParams(k))
			}
		}
		instant, ranged := promqlReference(selector(nil), "", window)
		var mu sync.Mutex
		var wg sync.WaitGroup
		for name, e := range instant {
			wg.Add(1)
			go func() {
				defer wg.Done()
				b := get("/api/v1/query", url.Values{"query": {e}, "time": {at}})
				mu.Lock()
				c.PromQL[name] = b
				mu.Unlock()
			}()
		}
		for name, e := range ranged {
			wg.Add(1)
			go func() {
				defer wg.Done()
				// Through rangeQuery, so a window over 38 days is split as
				// W, R and U were; re-encoded as one answer.
				rs, err := p.rangeQuery(ctx, fetchKey{expr: e, start: start.Unix(), end: end.Unix(), step: cpuWaitStep})
				if err != nil {
					t.Errorf("%s: %v", name, err)
					return
				}
				mu.Lock()
				c.PromQL[name] = encodeRange(rs)
				mu.Unlock()
			}()
		}
		wg.Wait()
		a := reduceCPUWait(series[0], series[1], series[2], eval, window, start, end)
		t.Run(c.Name, func(t *testing.T) {
			checkAgainstPromQL(t, a, func(name string) []byte { return c.PromQL[name] }, false)
			t.Logf("%d containers with stretches, %d with a normal, %d with candidates", len(a.stretches), len(a.normal), len(a.candidates))
			if dir := os.Getenv("TARE_TEST_COMPARE"); dir != "" {
				path := filepath.Join(dir, "cpuwait-compare-"+at+".tsv")
				writeComparison(t, path, a, func(name string) []byte { return c.PromQL[name] })
				t.Logf("side by side: %s", path)
			}
		})
		record = append(record, c)
	}
	if os.Getenv("TARE_RECORD_CPUWAIT") != "" {
		f, err := os.Create(cpuWaitFixture)
		if err != nil {
			t.Fatal(err)
		}
		z := gzip.NewWriter(f)
		if err := json.NewEncoder(z).Encode(record); err != nil {
			t.Fatal(err)
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func rangeParams(k fetchKey) url.Values {
	return url.Values{
		"query": {k.expr},
		"start": {strconv.FormatInt(k.start, 10)},
		"end":   {strconv.FormatInt(k.end, 10)},
		"step":  {strconv.FormatInt(int64(k.step/time.Second), 10)},
	}
}

// encodeRange writes series back as a range query's answer.
func encodeRange(rs []rangeSeries) []byte {
	result := make([]any, len(rs))
	for i, s := range rs {
		vals := make([]any, len(s.points))
		for j, p := range s.points {
			vals[j] = []any{p.t, strconv.FormatFloat(p.v, 'f', -1, 64)}
		}
		result[i] = map[string]any{"metric": s.labels, "values": vals}
	}
	b, _ := json.Marshal(map[string]any{"status": "success", "data": map[string]any{"resultType": "matrix", "result": result}})
	return b
}

// A range query past Prometheus' 11,000 points per series is split into
// parts that each fit, on the same grid of steps, and the parts' points are
// joined in time order: before, a window over 38 days failed every CPU wait
// range query.
func TestLongRangeQueriesAreSplit(t *testing.T) {
	var mu sync.Mutex
	var asked [][3]int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		start, _ := strconv.ParseInt(q.Get("start"), 10, 64)
		end, _ := strconv.ParseInt(q.Get("end"), 10, 64)
		step, _ := strconv.ParseInt(q.Get("step"), 10, 64)
		mu.Lock()
		asked = append(asked, [3]int64{start, end, step})
		mu.Unlock()
		if (end-start)/step+1 > maxRangePoints {
			w.WriteHeader(400)
			w.Write([]byte(`{"status":"error","error":"exceeded maximum resolution of 11,000 points per timeseries"}`))
			return
		}
		var vals []any
		for ts := start; ts <= end; ts += step {
			vals = append(vals, []any{ts, strconv.FormatInt(ts, 10)})
		}
		b, _ := json.Marshal(map[string]any{"status": "success", "data": map[string]any{"resultType": "matrix", "result": []any{
			map[string]any{"metric": map[string]string{"namespace": "ns", "pod": "p-0", "container": "app"}, "values": vals},
		}}})
		w.Write(b)
	}))
	defer srv.Close()

	p := New(NewHTTPTransport(srv.URL))
	end := time.Unix(1700000100, 0)
	start := end.Add(-90 * 24 * time.Hour)
	pts, err := p.queryRangeByKey("up", start, end, cpuWaitStep)
	if err != nil {
		t.Fatal(err)
	}
	got := pts[Key{Namespace: "ns", Pod: "p-0", Container: "app"}]
	want := int((end.Unix()-start.Unix())/300 + 1)
	if len(got) != want {
		t.Fatalf("%d points, want %d", len(got), want)
	}
	for i, pt := range got {
		if pt.t != start.Unix()+int64(i)*300 || pt.v != float64(pt.t) {
			t.Fatalf("point %d is %+v: not every step once, in order", i, pt)
		}
	}
	if len(asked) < 2 {
		t.Errorf("asked %v: not split", asked)
	}
}

// The rule's container half is three range queries and the mean: none of
// the PromQL reductions they replace is sent, and none of the three series
// twice.
func TestObserveCPUWaitAsksForEachSeriesOnce(t *testing.T) {
	c := agentCluster{agent: true, normal: 0.125, stretches: 100, candidates: []float64{0.5, 1.5}}
	f := newFakeProm(c.respond)
	defer f.Close()
	p := NewProm(f.URL)
	p.Now = c.now()
	p.SetPlacement(map[Key]Placement{{Namespace: "ns", Pod: "p-0", Container: "app"}: {NodeIP: "10.0.0.1"}})
	if _, err := p.Observe([]string{"ns"}, 7*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	sel := selector([]string{"ns"})
	wait, run, usage := cpuWaitExprs(sel, "")
	sent := f.queries()
	for _, e := range []string{wait, run, usage, cpuWaitMeanExpr(sel, "", 7*24*time.Hour)} {
		if n := countOf(sent, e); n != 1 {
			t.Errorf("sent %d times, want once: %s", n, truncate(e))
		}
	}
	instant, ranged := promqlReference(sel, "", 7*24*time.Hour)
	for name, e := range instant {
		if countOf(sent, e) > 0 {
			t.Errorf("the %s query is still sent", name)
		}
	}
	for name, e := range ranged {
		if countOf(sent, e) > 0 {
			t.Errorf("the %s range query is still sent", name)
		}
	}
}

func countOf(es []string, e string) int {
	n := 0
	for _, x := range es {
		if x == e {
			n++
		}
	}
	return n
}

// Values exactly on a threshold, which recorded data never hits: each
// comparison is the PromQL one (busy is U > 0.005; the normal counts W >=
// 0.001; a candidate is W >= 0.01, or a slowdown >= 1; waited is W >= 0.01).
func TestReduceCPUWaitThresholds(t *testing.T) {
	k := func(c string) Key { return Key{Namespace: "ns", Pod: "p-0", Container: c} }
	at := func(v float64) []point { return []point{{fixtureStart, v}} }
	// idle: U exactly 0.005, so not busy; ceiling: W = U, a slowdown of
	// exactly 1 with W under the idle floor.
	w := map[Key][]point{k("idle"): at(0.004), k("floor"): at(slowdownNormalMinWait), k("waited"): at(slowdownIdleFloor), k("ceiling"): at(0.0078125)}
	u := map[Key][]point{k("idle"): at(slowdownMinUsage), k("floor"): at(0.5), k("waited"): at(0.5), k("ceiling"): at(0.0078125)}
	eval := time.Unix(fixtureStart, 0)
	a := reduceCPUWait(w, u, u, eval, time.Hour, eval.Add(-time.Hour), eval)
	if _, ok := a.normal[k("idle")]; ok {
		t.Error("U at exactly slowdownMinUsage is busy")
	}
	if _, ok := a.coverage[k("idle")]; ok {
		t.Error("U at exactly slowdownMinUsage has a coverage")
	}
	if a.stretches[k("idle")] != 1 {
		t.Error("a stretch with W and U, however idle, is not counted")
	}
	if _, ok := a.normal[k("floor")]; !ok {
		t.Error("W at exactly slowdownNormalMinWait does not shape the normal")
	}
	if len(a.candidates[k("floor")]) != 0 || a.waited[k("floor")] != nil {
		t.Error("W under the idle floor and slowdown under 1 is a candidate, or waited")
	}
	if len(a.candidates[k("waited")]) != 1 || !a.waited[k("waited")][fixtureStart] {
		t.Error("W at exactly the idle floor is not a candidate, or not waited")
	}
	if c := a.candidates[k("ceiling")]; len(c) != 1 || c[0].v != 1 {
		t.Errorf("a slowdown of exactly 1 is not a candidate: %v", c)
	}
}

// A window that is not a whole number of 5 minutes (--window 7m) is still
// evaluated at the subquery's instants: the multiples of 5m since the epoch in
// (now-window, now]. Before, the range queries started at end-window, off that
// grid, and were evaluated between the instants the PromQL used.
func TestCPUWaitRangeOnSubqueryGrid(t *testing.T) {
	const step = int64(cpuWaitStep / time.Second)
	for _, window := range []time.Duration{7 * time.Minute, time.Hour + 3*time.Minute, time.Hour} {
		// 3m20s past a boundary, on one, and 4m59s past one: with the 7m
		// window the last puts now-window past the first boundary after
		// end-window, so the range has one point the subquery has not.
		for _, now := range []time.Time{time.Unix(1700003000, 123456789), time.Unix(1700002800, 0), time.Unix(1700003099, 0)} {
			t.Run(durationString(window)+" at "+now.Format("15:04:05.000"), func(t *testing.T) {
				// What the subquery would be evaluated at.
				ms := int64(cpuWaitStep / time.Millisecond)
				lo := now.UnixMilli() - window.Milliseconds()
				first := (lo/ms + 1) * ms / 1000
				last := now.UnixMilli() / ms * ms / 1000
				want := int((last-first)/step + 1)

				wait, run, usage := cpuWaitExprs(selector([]string{"ns"}), "")
				var mu sync.Mutex
				asked := map[string][]fetchKey{}
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					q := r.URL.Query()
					expr := q.Get("query")
					w.Header().Set("Content-Type", "application/json")
					if !strings.HasSuffix(r.URL.Path, "/query_range") {
						switch {
						case expr == agentPresentExpr:
							w.Write([]byte(vector("", 3)))
						case strings.Contains(expr, "tare_agent_"):
							w.Write([]byte(emptyVector))
						default:
							w.Write([]byte(vector("app", 0.5)))
						}
						return
					}
					start, _ := strconv.ParseInt(q.Get("start"), 10, 64)
					end, _ := strconv.ParseInt(q.Get("end"), 10, 64)
					st, _ := strconv.ParseInt(q.Get("step"), 10, 64)
					mu.Lock()
					asked[expr] = append(asked[expr], fetchKey{expr: expr, start: start, end: end, step: time.Duration(st) * time.Second})
					mu.Unlock()
					v := map[string]float64{wait: 0.05, run: 0.2, usage: 0.5}[expr]
					var rs []rangeSeries
					if v != 0 {
						// Where Prometheus evaluates a range query: start, then
						// every step up to end.
						s := rangeSeries{labels: map[string]string{"namespace": "ns", "pod": "p-0", "container": "app"}}
						for ts := start; ts <= end && st > 0; ts += st {
							s.points = append(s.points, point{ts, v})
						}
						rs = append(rs, s)
					}
					w.Write(encodeRange(rs))
				}))
				defer srv.Close()
				p := NewProm(srv.URL)
				p.Now = now
				obs, err := p.Observe([]string{"ns"}, window)
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range []string{wait, run, usage} {
					ks := asked[e]
					if len(ks) != 1 {
						t.Fatalf("asked %d times, want once: %s", len(ks), truncate(e))
					}
					k := ks[0]
					if k.step != cpuWaitStep || k.start%step != 0 || k.end%step != 0 {
						t.Errorf("start %d end %d step %v: off the 5m grid", k.start, k.end, k.step)
					}
					if k.end != last || k.start > first || k.start < first-step {
						t.Errorf("range [%d, %d] for the subquery's [%d, %d]: want the same instants, plus at most one before", k.start, k.end, first, last)
					}
					if window%cpuWaitStep == 0 && k.start != now.Truncate(cpuWaitStep).Add(-window).Unix() {
						t.Errorf("start %d: a whole number of 5 minutes starts at end-window", k.start)
					}
				}
				c := obs[Key{Namespace: "ns", Pod: "p-0", Container: "app"}].CPUWait
				if c.Stretches != want || c.first != first || c.last != last {
					t.Errorf("stretches %d from %d to %d, want %d from %d to %d", c.Stretches, c.first, c.last, want, first, last)
				}
				// Every stretch is busy, so the coverage is R/U at every one.
				if !c.Busy || c.Coverage != 0.2/0.5 {
					t.Errorf("coverage %v (busy %v), want %v", c.Coverage, c.Busy, 0.2/0.5)
				}
			})
		}
	}
}
