package metrics

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The per-day result cache (issue #19).
//
// A two-week window makes every query re-read two weeks of samples on every
// run, although all but the last day of them are history that cannot change.
// Some answers can be cut along UTC days and put back together EXACTLY: a
// maximum over the window is the maximum of the days' maxima, whatever the
// order, and a sample counted in two pieces changes nothing. Those queries are
// asked one piece at a time, and the pieces that are final are kept on disk.
//
// Only that shape is cut (see parseShardable):
//
//	OP by (L) (OP_over_time(X[R]))       a raw range
//	OP by (L) (OP_over_time(X[R:S]))     a subquery
//
// with OP max or min on both levels, L one of shardGroupings, and R at least a
// day. Why this is exact:
//
//   - Pieces. At evaluation time T the window is (T-R, T], or [T-R, T] on a
//     Prometheus before 3.0. It is cut at UTC midnights into contiguous pieces
//     (a, b], each asked as the same expression with range b-a at time=b. The
//     server applies the same boundary rule to every piece, so the pieces'
//     samples are the window's, a boundary sample at worst in two pieces,
//     which max and min do not notice.
//   - Subquery steps. Prometheus places a subquery's steps at absolute
//     multiples of the step (the first multiple at or after, or after, T-R),
//     not relative to T, so the pieces' steps are exactly the window's. The
//     inner expression at a step reads its own lookback and its own rate
//     windows, which do not depend on the piece.
//   - Merge. Per label set, the merged value is the max (min) of the pieces'
//     values with Prometheus' own NaN rule: NaN only if every value is NaN.
//     Values are kept raw, NaN and Inf included, until after the merge, then
//     filtered as every other answer is.
//   - Grouping. The merged answer's ORDER is not the server's, so only
//     groupings whose consumer reads one series per key are cut: by
//     (namespace,pod,container) and by (namespace,name).
//
// Everything else - quantiles, averages, counts, rates over the window,
// differences, `or` fallbacks, the one-hour trends - goes to Prometheus as it
// always did. A piece whose end is at least cacheMargin before T is final and
// cached; the newest piece and the oldest, partial one are asked every run.
// Any failed piece makes the whole expression fall back to the one full-window
// query, so a failure reads exactly as it did without the cache.

// cacheVersion is part of every key. Bump it whenever a query, the merge or
// the file format changes.
const cacheVersion = 1

// cacheMargin is how long before the run's evaluation time a piece must end
// to be final. Samples arrive late through remote write and federation; an
// hour is far beyond a scrape interval.
const cacheMargin = time.Hour

// DayCache keeps final per-day pieces of shardable queries on disk.
type DayCache struct {
	// Dir is the cache root, normally DefaultCacheDir.
	Dir string
	// Endpoint names the backend in the key. Empty means the transport's
	// description; the command line adds the cluster for a proxied service,
	// whose description alone is the same in every cluster.
	Endpoint string
	// Refresh reads nothing and rewrites every final piece (--refresh).
	Refresh bool
}

// DefaultCacheDir is os.UserCacheDir()/tare.
func DefaultCacheDir() (string, error) {
	d, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "tare"), nil
}

// shard is one piece (start, end] of a window, in Unix milliseconds.
type shard struct {
	start, end int64
	final      bool
}

const msPerDay = int64(24 * time.Hour / time.Millisecond)

// dayShards cuts (end-rng, end] at UTC midnights. It returns nil when no piece
// would be final, and the query is then asked whole.
func dayShards(end int64, rng time.Duration) []shard {
	if rng < 24*time.Hour {
		return nil
	}
	start := end - rng.Milliseconds()
	d0 := start
	if r := floorMod(start, msPerDay); r != 0 {
		d0 = start - r + msPerDay
	}
	var out []shard
	if d0 > start {
		out = append(out, shard{start: start, end: d0})
	}
	last := d0
	for d := d0; d+msPerDay <= end-cacheMargin.Milliseconds(); d += msPerDay {
		out = append(out, shard{start: d, end: d + msPerDay, final: true})
		last = d + msPerDay
	}
	if last == d0 {
		return nil
	}
	return append(out, shard{start: last, end: end})
}

func floorMod(a, b int64) int64 { return ((a % b) + b) % b }

// shardGroupings are the `by` clauses whose consumers read one series per
// key, so that the merged answer's order cannot matter.
var shardGroupings = map[string]bool{"namespace,pod,container": true, "namespace,name": true}

var shardHead = regexp.MustCompile(`^(max|min) by \(([a-z_,]*)\) \((max|min)_over_time\((.*)\)\)$`)

// shardExpr is a shardable expression taken apart.
type shardExpr struct {
	op, by, arg, step string
	rng               time.Duration
}

func (s shardExpr) piece(rangeMs int64) string {
	r := promDurationMs(rangeMs)
	if s.step != "" {
		r += ":" + s.step
	}
	return fmt.Sprintf(`%s by (%s) (%s_over_time(%s[%s]))`, s.op, s.by, s.op, s.arg, r)
}

// shardable reports whether expr is cut into days when a cache is set.
func shardable(expr string) bool {
	_, ok := parseShardable(expr)
	return ok
}

func parseShardable(expr string) (shardExpr, bool) {
	m := shardHead.FindStringSubmatch(expr)
	if m == nil || m[1] != m[3] || !shardGroupings[m[2]] {
		return shardExpr{}, false
	}
	body := m[4]
	// The range is the last top-level bracket, and it must end the body.
	open, ok := lastTopLevelBracket(body)
	if !ok || !strings.HasSuffix(body, "]") {
		return shardExpr{}, false
	}
	arg, rng := body[:open], body[open+1:len(body)-1]
	if !singleOperand(arg) {
		return shardExpr{}, false
	}
	s := shardExpr{op: m[1], by: m[2], arg: arg}
	r, step, _ := strings.Cut(rng, ":")
	d, err := parsePromDuration(r)
	if err != nil {
		return shardExpr{}, false
	}
	if strings.Contains(rng, ":") {
		if _, err := parsePromDuration(step); err != nil {
			return shardExpr{}, false
		}
		s.step = step
	}
	s.rng = d
	return s, d >= 24*time.Hour
}

// scan walks a PromQL fragment outside string literals, calling f with each
// byte and the bracket depth before it. It reports false on unbalanced input.
func scan(s string, f func(i int, c byte, depth int)) bool {
	depth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '"' || c == '\'' || c == '`' {
			q := c
			for i++; i < len(s) && s[i] != q; i++ {
				if s[i] == '\\' && q != '`' {
					i++
				}
			}
			if i >= len(s) {
				return false
			}
			continue
		}
		f(i, c, depth)
		switch c {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
			if depth < 0 {
				return false
			}
		}
	}
	return depth == 0
}

func lastTopLevelBracket(s string) (int, bool) {
	at := -1
	ok := scan(s, func(i int, c byte, depth int) {
		if c == '[' && depth == 0 {
			at = i
		}
	})
	return at, ok && at > 0
}

// singleOperand accepts what a range or a subquery can apply to as a whole: a
// selector, a function call or a parenthesised expression, with no @ (which
// pins time to something other than the piece) anywhere in it.
func singleOperand(s string) bool {
	ident := 0
	for ident < len(s) && (s[ident] == '_' || s[ident] == ':' || s[ident] >= 'a' && s[ident] <= 'z' ||
		s[ident] >= 'A' && s[ident] <= 'Z' || ident > 0 && s[ident] >= '0' && s[ident] <= '9') {
		ident++
	}
	groups, bad := 0, false
	ok := scan(s, func(i int, c byte, depth int) {
		if c == '@' {
			bad = true
		}
		if depth == 0 && i >= ident {
			switch c {
			case '(', '{':
				groups++
			case ')', '}':
			default:
				bad = true // anything at the top level outside the one group
			}
		}
	})
	if !ok || bad || groups > 1 {
		return false
	}
	if groups == 0 {
		return ident == len(s) && ident > 0
	}
	return ident == 0 && s[0] == '(' || ident > 0
}

var promDurationRE = regexp.MustCompile(`^([0-9]+)(ms|s|m|h|d|w|y)$`)

func parsePromDuration(s string) (time.Duration, error) {
	m := promDurationRE.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("not a single-unit duration: %q", s)
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, err
	}
	unit := map[string]time.Duration{"ms": time.Millisecond, "s": time.Second, "m": time.Minute, "h": time.Hour,
		"d": 24 * time.Hour, "w": 7 * 24 * time.Hour, "y": 365 * 24 * time.Hour}[m[2]]
	return time.Duration(n) * unit, nil
}

// promDurationMs renders milliseconds in the largest unit that is exact.
func promDurationMs(ms int64) string {
	for _, u := range []struct {
		n    int64
		name string
	}{{msPerDay, "d"}, {3600_000, "h"}, {60_000, "m"}, {1000, "s"}} {
		if ms%u.n == 0 {
			return fmt.Sprintf("%d%s", ms/u.n, u.name)
		}
	}
	return fmt.Sprintf("%dms", ms)
}

func formatEvalTime(ms int64) string {
	return strconv.FormatFloat(float64(ms)/1000, 'f', 3, 64)
}

// cacheEndpoint names the backend in the cache key.
func (p *Prom) cacheEndpoint() string {
	if p.Cache != nil && p.Cache.Endpoint != "" {
		return p.Cache.Endpoint
	}
	return p.transport.Describe()
}

// cacheEntry is one final piece on disk. The key fields are stored too, and an
// entry whose fields do not match what was asked for is ignored.
type cacheEntry struct {
	Version  int           `json:"version"`
	Endpoint string        `json:"endpoint"`
	Expr     string        `json:"expr"`
	Start    int64         `json:"start"`
	End      int64         `json:"end"`
	Result   []cachedValue `json:"result"`
}

type cachedValue struct {
	Metric map[string]string `json:"metric"`
	Value  string            `json:"value"`
}

func (c *DayCache) path(endpoint, expr string, start, end int64) string {
	h := sha256.New()
	fmt.Fprintf(h, "%d\x00%s\x00%s\x00%d\x00%d", cacheVersion, endpoint, expr, start, end)
	sum := hex.EncodeToString(h.Sum(nil))
	return filepath.Join(c.Dir, fmt.Sprintf("v%d", cacheVersion), sum[:2], sum+".json")
}

func (c *DayCache) read(endpoint, expr string, start, end int64) ([]sample, bool) {
	if c.Refresh {
		return nil, false
	}
	b, err := os.ReadFile(c.path(endpoint, expr, start, end))
	if err != nil {
		return nil, false
	}
	var e cacheEntry
	if json.Unmarshal(b, &e) != nil || e.Version != cacheVersion || e.Endpoint != endpoint ||
		e.Expr != expr || e.Start != start || e.End != end || e.Result == nil {
		return nil, false
	}
	out := make([]sample, 0, len(e.Result))
	for _, r := range e.Result {
		v, err := strconv.ParseFloat(r.Value, 64)
		if err != nil {
			return nil, false
		}
		out = append(out, sample{labels: r.Metric, value: v})
	}
	return out, true
}

// write stores a piece atomically: a temporary file renamed into place, so a
// reader sees a whole entry or none. A failure only costs the next run a query.
func (c *DayCache) write(endpoint, expr string, start, end int64, raw []sample) {
	e := cacheEntry{Version: cacheVersion, Endpoint: endpoint, Expr: expr, Start: start, End: end,
		Result: make([]cachedValue, 0, len(raw))}
	for _, s := range raw {
		e.Result = append(e.Result, cachedValue{Metric: s.labels, Value: strconv.FormatFloat(s.value, 'g', -1, 64)})
	}
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	path := c.path(endpoint, expr, start, end)
	if os.MkdirAll(filepath.Dir(path), 0o755) != nil {
		return
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return
	}
	_, werr := f.Write(b)
	if cerr := f.Close(); werr != nil || cerr != nil {
		os.Remove(f.Name())
		return
	}
	if os.Rename(f.Name(), path) != nil {
		os.Remove(f.Name())
	}
}

// shardPlan is how a prefetched expression is fetched in pieces.
type shardPlan struct {
	expr   shardExpr
	shards []shard
	exprs  []string // each piece's expression
}

func (p *Prom) planShards(expr string) (shardPlan, bool) {
	if p.Cache == nil {
		return shardPlan{}, false
	}
	s, ok := parseShardable(expr)
	if !ok {
		return shardPlan{}, false
	}
	shards := dayShards(p.now().UnixMilli(), s.rng)
	if shards == nil {
		return shardPlan{}, false
	}
	pl := shardPlan{expr: s, shards: shards}
	for _, sh := range shards {
		pl.exprs = append(pl.exprs, s.piece(sh.end-sh.start))
	}
	return pl, true
}

// shardTasks are the requests that answer c for expr in pieces: one per piece
// not read from the cache. The last one to finish merges the pieces into c,
// stores the final ones, and closes c.done; if any piece failed it asks the
// whole window instead, so the answer or the error is the uncached one.
func (p *Prom) shardTasks(name, expr string, pl shardPlan, c *call) []task {
	endpoint := p.cacheEndpoint()
	pieces := make([][]sample, len(pl.shards))
	errs := make([]error, len(pl.shards))
	var fetch []int
	for i, sh := range pl.shards {
		if sh.final {
			if got, ok := p.Cache.read(endpoint, pl.exprs[i], sh.start, sh.end); ok {
				pieces[i] = got
				continue
			}
		}
		fetch = append(fetch, i)
	}
	if len(fetch) == 0 { // cannot happen: the newest piece is never final
		fetch = append(fetch, len(pl.shards)-1)
	}
	var mu sync.Mutex
	left := len(fetch)
	finish := func(ctx context.Context) {
		for _, err := range errs {
			if err != nil {
				c.samples, c.err = p.instantQuery(ctx, expr)
				close(c.done)
				return
			}
		}
		for _, i := range fetch {
			if sh := pl.shards[i]; sh.final {
				p.Cache.write(endpoint, pl.exprs[i], sh.start, sh.end, pieces[i])
			}
		}
		c.samples = measured(mergePieces(pl.expr.op, pieces))
		close(c.done)
	}
	tasks := make([]task, len(fetch))
	for n, i := range fetch {
		tasks[n] = task{name: name, run: func(ctx context.Context) {
			got, err := p.instantRaw(ctx, pl.exprs[i], formatEvalTime(pl.shards[i].end))
			mu.Lock()
			pieces[i], errs[i] = got, err
			left--
			last := left == 0
			mu.Unlock()
			if last {
				finish(ctx)
			}
		}}
	}
	return tasks
}

// mergePieces combines the pieces' raw answers per label set with
// Prometheus' max/min rule, NaN losing to any number. The order is by labels.
func mergePieces(op string, pieces [][]sample) []sample {
	byKey := map[string]*sample{}
	var keys []string
	for _, piece := range pieces {
		for _, s := range piece {
			k := labelKey(s.labels)
			cur, ok := byKey[k]
			if !ok {
				s := s
				byKey[k] = &s
				keys = append(keys, k)
				continue
			}
			if math.IsNaN(cur.value) || (op == "max" && s.value > cur.value) || (op == "min" && s.value < cur.value) {
				cur.value = s.value
			}
		}
	}
	sort.Strings(keys)
	out := make([]sample, len(keys))
	for i, k := range keys {
		out[i] = *byKey[k]
	}
	return out
}

func labelKey(l map[string]string) string {
	b, _ := json.Marshal(l) // map keys are sorted
	return string(b)
}
