// Package tui is the interactive report: one row per finding, the evidence
// one keystroke away, and a usage plot fetched on demand.
package tui

import (
	"fmt"
	"os"
	"strings"

	"golang.org/x/term"

	"github.com/2listic/tare/internal/analyze"
	"github.com/2listic/tare/internal/metrics"
	"github.com/2listic/tare/internal/render"
	"github.com/2listic/tare/internal/report"
)

// The interactive report. It exists because -v is all-or-nothing: on a cluster
// with three hundred containers the evidence for every row at once is not a
// report, it is a log. Here the evidence is one keystroke away for the row you
// are looking at and invisible for the rest.
//
// It is hand-rolled on golang.org/x/term, which is already in the module graph
// through client-go, so the interactive mode costs no new dependency. The
// alternative was a rendering framework and about a dozen transitive modules
// for a list with an expander in it.
//
// The rules the HTML report follows apply here too, for the same reason: a
// withheld recommendation renders as "withheld" and never as a blank or a zero,
// and the signals the run could not see are in the header rather than hidden
// behind a key.

// tuiModel is the whole state, kept pure so the layout can be tested without a
// terminal. Nothing in here reads or writes a file descriptor.
type tuiModel struct {
	rows    []tuiRow
	source  string
	window  string
	missing []string
	demo    bool
	summary string

	filter   string // verdict filter; empty means all
	search   string // incremental substring match on the workload
	scanning bool   // true while / is being typed
	cursor   int    // index into visible()
	offset   int    // first visible row, for scrolling
	expanded map[int]bool
	focus    codeFocus // the selected code of the cursor row, if any
	hits     []tuiHit  // what each screen line of the last frame shows, for clicks
	partial  []byte    // the start of a mouse report whose rest is in the next read

	help       bool // the help screen ('?') replaces the list
	helpOffset int  // first help line on screen

	usage     func(analyze.Finding) (cpu, mem metrics.Series, err error)
	usageNote string // why there is no plot, when usage is nil
	pending   int    // row whose usage is fetched after the next frame, -1 for none
}

type tuiRow struct {
	verdict    string
	confidence string
	name       string // namespace/workload, plus [container] when it differs
	search     string // the full namespace/Kind/name [container], so search still finds a kind
	cpu, mem   string
	pressure   string
	withheld   bool
	detail     []string    // the resource table, always shown when expanded
	codes      []codeToken // selectable; a code's sentence is shown on request

	finding analyze.Finding
	plot    *tuiPlot // nil until fetched
}

type tuiPlot struct {
	cpu, mem metrics.Series
	err      error
}

func newTUIModel(r *report.Report) *tuiModel {
	m := &tuiModel{
		source: r.Source, window: r.Window, missing: analyze.GapTexts(r.Missing), demo: r.Demo,
		expanded: map[int]bool{}, focus: noFocus,
		usage: r.Usage, usageNote: r.UsageNote, pending: -1,
	}
	for _, f := range r.Findings {
		m.rows = append(m.rows, tuiRow{
			verdict:    string(f.Verdict),
			confidence: string(f.Confidence),
			name:       tuiName(f),
			search:     strings.ToLower(fmt.Sprintf("%s/%s [%s]", f.Namespace, f.Workload, f.Container)),
			cpu:        render.Arrow(render.Milli(f.CPURequest), render.CPURec(f)),
			mem:        render.Arrow(render.Human(f.MemRequest), render.MemRec(f)),
			pressure:   render.PressureCell(f),
			withheld:   f.RecCPU == 0 && f.RecMem == 0,
			detail:     tuiDetail(f),
			codes:      codeTokens(f),
			finding:    f,
		})
	}
	m.summary = tuiSummary(r.Findings)
	return m
}

// tuiName is the row label in the same short form as the table view: no kind
// for a Deployment, and no container when it is named after the workload,
// which is most of them.
func tuiName(f analyze.Finding) string {
	name := f.Namespace + "/" + render.WorkloadCell(f.Workload, 1<<10)
	_, base, _ := strings.Cut(f.Workload, "/")
	if f.Container != base {
		name += " [" + f.Container + "]"
	}
	return name
}

func tuiSummary(fs []analyze.Finding) string {
	s := report.Totals(fs)
	out := render.VerdictCounts(fs)
	if s.Workloads > 0 {
		out += fmt.Sprintf("  ·  requests lowered %s CPU, %s mem", render.CPUDelta(-s.CPUMillicores), render.MemDelta(-s.MemBytes))
	}
	// The add-back figure is never folded into the reclaim figure. Summing only
	// the positive side is how the headline once came out optimistic by exactly
	// the amount the reader most needed to see.
	if s.AddWorkloads > 0 {
		out += fmt.Sprintf("  ·  raised %s CPU, %s mem", render.CPUDelta(s.AddCPUMillicores), render.MemDelta(s.AddMemBytes))
	}
	return out
}

// visible is the row indices passing the current filter and search, in order.
func (m *tuiModel) visible() []int {
	var out []int
	for i, r := range m.rows {
		if m.filter != "" && r.verdict != m.filter {
			continue
		}
		if m.search != "" && !strings.Contains(r.search, strings.ToLower(m.search)) {
			continue
		}
		out = append(out, i)
	}
	return out
}

const (
	ansiReset = "\x1b[0m"
	ansiDim   = "\x1b[2m"
	ansiBold  = "\x1b[1m"
	ansiRev   = "\x1b[7m"
)

// verdictColour is deliberately coarse. Severity is the verdict's job; a
// gradient here would invent precision the analysis does not have.
func verdictColour(v string) string {
	switch v {
	case "SATURATED":
		return "\x1b[31m" // red: needs more, now
	case "LEAKING":
		return "\x1b[35m" // magenta: sizing cannot fix it
	case "WASTE":
		return "\x1b[33m"
	case "IDLE":
		return "\x1b[34m"
	case "OK":
		return "\x1b[32m"
	default:
		return "\x1b[36m" // UNVERIFIED, BLOCKED, CONFLICT: tare declining to answer
	}
}

// lines renders the whole screen. It returns exactly height lines, already
// padded, so the caller can write them without clearing and without flicker.
func (m *tuiModel) lines(width, height int) []string {
	if width < 40 {
		width = 40
	}
	if height < 8 {
		height = 8
	}
	vis := m.visible()

	head := m.header(width)
	foot := m.footer(width, vis)
	body := height - len(head) - len(foot)
	if body < 1 {
		body = 1
	}

	if m.help {
		// The column titles belong to the list, not to the help.
		head = head[:len(head)-1]
		m.hits = make([]tuiHit, height)
		for i := range m.hits {
			m.hits[i] = tuiHit{row: -1}
		}
		out := append(head, m.helpBody(width, body+1)...)
		return append(out, foot...)
	}

	// Build the body as a flat list of (rowIndex, text) so an expanded row's
	// evidence scrolls with it rather than being a separate pane that can
	// disagree with the selection.
	type line struct {
		text  string
		sel   int // index into vis, -1 for evidence continuation lines
		row   int // index into vis of the row this line belongs to
		spans []codeSpan
	}
	var flat []line
	focusAt := -1 // the last line of the selected code and its explanation
	for vi, ri := range vis {
		flat = append(flat, line{m.rowLine(m.rows[ri], width, vi == m.cursor, m.expanded[ri]), vi, vi, nil})
		if !m.expanded[ri] {
			continue
		}
		for _, d := range m.rows[ri].detail {
			flat = append(flat, line{"      " + render.Clip(d, width-7), -1, vi, nil})
		}
		code, open := m.focusOn(ri, vis)
		cl, cs := codeLines(m.rows[ri].codes, width, code)
		for i := range cl {
			for _, s := range cs[i] {
				if s.code == code {
					focusAt = len(flat)
				}
			}
			flat = append(flat, line{cl[i], -1, vi, cs[i]})
		}
		for _, d := range m.plotLines(ri, width-13) {
			flat = append(flat, line{"      " + render.Clip(d, width-7), -1, vi, nil})
		}
		if open {
			for _, l := range explanation(m.rows[ri].codes, width, code) {
				focusAt = len(flat)
				flat = append(flat, line{l, -1, vi, nil})
			}
		}
	}

	// Keep the cursor on screen. The offset is stored so paging does not jump
	// the view every time a row is expanded.
	cursorAt := 0
	for i, l := range flat {
		if l.sel == m.cursor {
			cursorAt = i
			break
		}
	}
	if cursorAt < m.offset {
		m.offset = cursorAt
	}
	if cursorAt >= m.offset+body {
		m.offset = cursorAt - body + 1
	}
	if focusAt >= m.offset+body {
		m.offset = focusAt - body + 1 // the selected code and its sentence
	}
	if m.offset > len(flat)-body {
		m.offset = len(flat) - body
	}
	if m.offset < 0 {
		m.offset = 0
	}

	out := head
	m.hits = make([]tuiHit, 0, height)
	for range head {
		m.hits = append(m.hits, tuiHit{row: -1})
	}
	for i := m.offset; i < m.offset+body; i++ {
		if i < len(flat) {
			out = append(out, flat[i].text)
			m.hits = append(m.hits, tuiHit{row: flat[i].row, head: flat[i].sel >= 0, spans: flat[i].spans})
		} else {
			out = append(out, "")
			m.hits = append(m.hits, tuiHit{row: -1})
		}
	}
	return append(out, foot...)
}

func (m *tuiModel) header(width int) []string {
	title := fmt.Sprintf(" tare  %s  ·  window %s  ·  %d containers", m.source, m.window, len(m.rows))
	out := []string{ansiBold + render.Pad(render.Clip(title, width), width) + ansiReset}

	if m.demo {
		out = append(out, "\x1b[33m"+render.Pad(render.Clip(" DEMO DATA — simulated workloads, no cluster was read", width), width)+ansiReset)
	}
	// A signal that is absent is not a signal that is zero, and an interactive
	// report that hides that behind a keystroke is worse than the table, which
	// at least prints it whether you wanted it or not.
	for _, g := range m.missing {
		out = append(out, "\x1b[31m"+render.Pad(render.Clip(" ! "+g, width), width)+ansiReset)
	}

	tabs := " [a]ll"
	for _, v := range []struct{ label, verdict string }{
		{"[s]aturated", "SATURATED"}, {"[w]aste", "WASTE"}, {"[i]dle", "IDLE"},
		{"[l]eaking", "LEAKING"}, {"[u]nverified", "UNVERIFIED"},
	} {
		label := " " + v.label
		if m.filter == v.verdict {
			label = ansiRev + label + ansiReset
		}
		tabs += label
	}
	if m.scanning {
		tabs += "   /" + m.search + "█"
	} else if m.search != "" {
		tabs += "   /" + m.search
	}
	out = append(out, render.Pad(render.Clip(tabs, width), width))
	return append(out, ansiDim+render.Pad(render.Clip("  VERDICT     CONF    WORKLOAD", width), width)+ansiReset)
}

func (m *tuiModel) footer(width int, vis []int) []string {
	n := len(vis)
	focused := false
	if m.cursor < n {
		code, _ := m.focusOn(vis[m.cursor], vis)
		focused = code >= 0
	}
	keys := m.footerKeys(width, n, focused)
	if m.help {
		keys = " ↑↓ scroll  ? esc close  q quit"
	}
	if m.scanning {
		keys = " typing a filter — ⏎ accept, esc cancel" + fmt.Sprintf("   (%d shown)", n)
	}
	return []string{
		ansiDim + render.Pad(render.Clip(" "+m.summary, width), width) + ansiReset,
		ansiRev + render.Pad(render.Clip(keys, width), width) + ansiReset,
	}
}

func (m *tuiModel) rowLine(r tuiRow, width int, selected, expanded bool) string {
	marker := "▸"
	if expanded {
		marker = "▾"
	}
	// Numbers are right-hand columns of fixed width so the eye can run down
	// them; the workload name takes whatever is left.
	//
	// rowFixed is every column except the name, counted exactly: a leading
	// space, the expander, a space, the verdict (10), a space, the confidence
	// (6), a space, a space before the numbers, and the two 16-wide number
	// columns with two spaces between them. Getting this wrong by one makes every
	// row wrap, which shifts the whole frame and leaves the previous screen
	// showing underneath.
	const rowFixed = 1 + 1 + 1 + 10 + 1 + 6 + 1 + 1 + 16 + 2 + 16
	nameW := width - rowFixed
	if nameW < 10 {
		nameW = 10
	}
	// padTo, not %-16s: Go's width verb counts bytes, and the arrow between the
	// current value and the recommendation is three bytes for one column. Every
	// number cell was under-padded by two per arrow, which walked the columns
	// out of alignment by a different amount on every row.
	// Two spaces between them: "2000m → withheld" is exactly 16 and ran into
	// the memory cell with one.
	nums := render.PadTo(r.cpu, 16) + "  " + render.PadTo(r.mem, 16)

	// The left of the row is measured and clipped BEFORE any styling is put on
	// it. Clipping a string that already contains escape sequences counts those
	// bytes as columns: the dim wrapper around a withheld cell is eight runes
	// that occupy no width, so the row lost eight real characters off its right
	// edge and the recommendation read "1.0Gi -> wit...".
	head := marker + " " + render.PadTo(r.verdict, 10) + " " + render.PadTo(r.confidence, 6) + " "
	budget := width - 1 - len([]rune(nums)) - 1
	if n := budget - len([]rune(head)); n > 0 {
		head += render.PadTo(render.Clip(r.name, n), n)
	}
	head = render.Clip(head, max(budget, 0))

	body := head + " " + nums
	if r.withheld {
		// Dim the numbers only, and only after the widths are settled.
		body = head + " " + ansiDim + nums + ansiReset
	}

	line := " " + verdictColour(r.verdict) + body + ansiReset
	if selected {
		line = ansiRev + " " + render.Pad(render.StripANSI(body), width-1) + ansiReset
	}
	return line
}

// Run takes over the terminal. It restores it on every exit path, including
// a panic: leaving a user's shell in raw mode with no cursor is the kind of
// thing that gets a tool uninstalled.
func Run(r *report.Report) error {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return fmt.Errorf("-o tui needs an interactive terminal; use -o table or -o html when redirecting")
	}
	state, err := term.MakeRaw(fd)
	if err != nil {
		return fmt.Errorf("cannot put the terminal in raw mode: %w", err)
	}
	restore := func() {
		fmt.Print(mouseOff + "\x1b[?25h\x1b[?1049l") // mouse off, cursor back, leave the alternate screen
		term.Restore(fd, state)
	}
	defer restore()
	defer func() {
		if p := recover(); p != nil {
			restore()
			panic(p)
		}
	}()

	fmt.Print("\x1b[?1049h\x1b[?25l" + mouseOn) // alternate screen, hide cursor, report clicks

	m := newTUIModel(r)
	buf := make([]byte, 256) // room for a burst of mouse reports
	for {
		w, h, err := term.GetSize(int(os.Stdout.Fd()))
		if err != nil || w <= 0 {
			w, h = 100, 30
		}
		fmt.Print("\x1b[H\x1b[2J")
		fmt.Print(strings.Join(m.lines(w, h), "\r\n"))

		n, err := os.Stdin.Read(buf)
		if err != nil || n == 0 {
			return nil
		}
		if quit := m.key(buf[:n]); quit {
			return nil
		}
		// The fetch runs after a frame that says it is running: a range query
		// through the API server proxy takes long enough to look like a hang.
		if m.pending >= 0 {
			fmt.Print("\x1b[H\x1b[2J")
			fmt.Print(strings.Join(m.lines(w, h), "\r\n"))
			m.fetchPending()
		}
	}
}

// fetchPending runs the query key() queued. Separate so a test can drive it.
func (m *tuiModel) fetchPending() {
	if m.pending < 0 {
		return
	}
	row := &m.rows[m.pending]
	cpu, mem, err := m.usage(row.finding)
	row.plot = &tuiPlot{cpu: cpu, mem: mem, err: err}
	m.pending = -1
}

// plotLines is the usage over the window for an expanded row: CPU and memory
// as two charts, never one with two scales.
func (m *tuiModel) plotLines(ri, width int) []string {
	r := m.rows[ri]
	switch {
	case m.usage == nil:
		if m.usageNote == "" {
			return nil
		}
		return []string{fmt.Sprintf("%-15s%s", "plot", m.usageNote)}
	case r.plot == nil:
		return []string{fmt.Sprintf("%-15s%s", "plot", "fetching usage over the window…")}
	case r.plot.err != nil:
		return []string{fmt.Sprintf("%-15scannot fetch: %v", "plot", r.plot.err)}
	}
	f := r.finding
	cores := func(m int64) float64 { return float64(m) / 1000 }
	recOnly := func(rec, cur int64) int64 {
		if rec == cur {
			return 0
		}
		return rec
	}
	return stackPlots(width,
		newPlot("cpu", r.plot.cpu, func(v float64) string { return fmt.Sprintf("%.0fm", v*1000) }, []plotMark{
			{"request", cores(f.CPURequest)}, {"limit", cores(f.CPULimit)}, {"rec", cores(recOnly(f.RecCPU, f.CPURequest))},
		}),
		newPlot("memory", r.plot.mem, usageBytes, []plotMark{
			{"request", float64(f.MemRequest)}, {"limit", float64(f.MemLimit)}, {"rec", float64(recOnly(f.RecMem, f.MemRequest))},
		}))
}

// key applies one input event and reports whether to quit. It is separate from
// the loop so the whole interaction can be driven from a test.
func (m *tuiModel) key(b []byte) bool {
	if b = m.joinPartial(b); len(b) == 0 {
		return false
	}
	vis := m.visible()

	if isMouse(b) && m.help {
		m.helpMouse(b)
		return false
	}
	if m.help {
		return m.helpKey(b)
	}
	if isMouse(b) {
		if !m.scanning {
			m.mouse(b)
		}
		return false
	}

	// An escape sequence: arrow keys arrive as ESC [ A..D.
	if len(b) >= 3 && b[0] == 0x1b && b[1] == '[' {
		switch b[2] {
		case 'A':
			m.focus = noFocus
			m.move(-1, vis)
		case 'B':
			m.focus = noFocus
			m.move(1, vis)
		// ← and → walk the codes of an open row, never while a search is
		// being typed: the search has no cursor to move, and a code
		// selected behind it opened an explanation nobody asked for.
		case 'C':
			if !m.scanning {
				m.codeKey(1, vis)
			}
		case 'D':
			if !m.scanning {
				m.codeKey(-1, vis)
			}
		case '5':
			m.focus = noFocus
			m.move(-10, vis)
		case '6':
			m.focus = noFocus
			m.move(10, vis)
		}
		return false
	}

	if m.scanning {
		switch b[0] {
		case 0x1b: // esc: abandon the search, not just the typing
			m.scanning, m.search = false, ""
		case '\r', '\n':
			m.scanning = false
		case 0x7f, 0x08:
			if m.search != "" {
				m.search = m.search[:len(m.search)-1]
			}
		default:
			if b[0] >= 0x20 && b[0] < 0x7f {
				m.search += string(b[:1])
			}
		}
		m.cursor, m.offset, m.focus = 0, 0, noFocus
		return false
	}

	switch b[0] {
	case 'q', 0x03: // q, Ctrl-C
		return true
	case 0x1b: // esc: leave the codes
		m.focus = noFocus
	case 'j':
		m.focus = noFocus
		m.move(1, vis)
	case 'k':
		m.focus = noFocus
		m.move(-1, vis)
	case 'g':
		m.cursor, m.offset, m.focus = 0, 0, noFocus
	case 'G':
		m.cursor = max(len(vis)-1, 0) // an empty view has no last row
		m.focus = noFocus
	case '\r', '\n', ' ':
		if m.cursor < len(vis) {
			if code, _ := m.focusOn(vis[m.cursor], vis); code >= 0 {
				m.focus.open = !m.focus.open // a selected code: its explanation
				break
			}
		}
		m.toggleRow(vis)
	case '?':
		m.help, m.helpOffset = true, 0
	case '/':
		m.scanning, m.search = true, ""
	case 'a':
		m.setFilter("")
	case 's':
		m.setFilter("SATURATED")
	case 'w':
		m.setFilter("WASTE")
	case 'i':
		m.setFilter("IDLE")
	case 'l':
		m.setFilter("LEAKING")
	case 'u':
		m.setFilter("UNVERIFIED")
	}
	return false
}

// toggleRow opens or closes the cursor row, queueing its usage plot.
func (m *tuiModel) toggleRow(vis []int) {
	if m.cursor < len(vis) {
		ri := vis[m.cursor]
		m.expanded[ri] = !m.expanded[ri]
		if m.expanded[ri] && m.rows[ri].plot == nil && m.usage != nil {
			m.pending = ri
		}
	}
}

// setFilter resets the cursor: keeping an index across a filter change selects
// a different workload than the one that was highlighted, which is how an
// operator ends up reading the evidence for the wrong container. It clears the
// selected code too, as every other jump of the cursor does: kept, it came
// back with its explanation open whenever its row reached the cursor again.
func (m *tuiModel) setFilter(v string) {
	if m.filter == v {
		v = "" // pressing the active filter again clears it
	}
	m.filter, m.cursor, m.offset, m.focus = v, 0, 0, noFocus
}

func (m *tuiModel) move(d int, vis []int) {
	m.cursor += d
	if m.cursor < 0 {
		m.cursor = 0
	}
	if m.cursor >= len(vis) {
		m.cursor = len(vis) - 1
	}
	if m.cursor < 0 {
		m.cursor = 0
	}
}
