package ui

import (
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// Steps renders a command as a checklist: one line per step that went well,
// and an open block under a step that needs attention.
//
//	✓ Credentials     test mode · key authenticates against https://api.reevit.io
//	✗ Project
//	│  ✗ project manifest is missing
//	│    → reevit init
//	! Environment
//	│  ! REEVIT_ORG_ID is not set
//
// A step that passed folds to its summary, because nobody needs to read four
// confirmations to learn that nothing is wrong. A step with a warning or a
// failure shows only the rows that want attention, so the screen is the to-do
// list.
//
// The output is append-only. Rows are collected while a step runs and written
// when it ends, so a log file or a CI transcript reads top to bottom with no
// escape sequences in it. On a terminal there is one addition: the step in
// progress is shown on a single line that is rewritten in place and replaced
// by the result. The cursor never moves up, so a line that wrapped or output
// from another writer cannot corrupt what is already on screen.
type Steps struct {
	out   io.Writer
	sty   Styler
	live  bool
	quiet bool
	width int

	cur     *step
	painted bool // the active line is on screen, without a newline
}

// StepsOptions describes the destination a Steps writes to.
type StepsOptions struct {
	// Live rewrites the active step's line in place. Set it only when the
	// destination is a terminal.
	Live bool
	// Quiet drops the steps that only confirm and prints the rest as flat
	// rows, without headers.
	Quiet bool
	// Width is the terminal width; DefaultWidth when not positive.
	Width int
}

type rowKind int

const (
	rowPass rowKind = iota
	rowWarn
	rowFail
	rowNote
	rowPlan
)

type stepRow struct {
	kind    rowKind
	text    string
	remedy  string
	details []string
}

type step struct {
	label string
	rows  []stepRow

	// working marks a step opened by Working: one that has announced itself
	// and is waiting for Finish.
	working bool
}

// labelWidth is the column the summary starts at, measured from the label.
// Wide enough for every step name the CLI uses except the ones that carry a
// file name, which simply push their summary right.
const labelWidth = 14

// NewSteps builds a renderer for one command run.
func NewSteps(out io.Writer, sty Styler, opts StepsOptions) *Steps {
	width := opts.Width
	if width <= 0 {
		width = DefaultWidth
	}

	return &Steps{out: out, sty: sty, live: opts.Live && !opts.Quiet, quiet: opts.Quiet, width: width}
}

// Begin starts a step. Any step still open is ended first.
func (s *Steps) Begin(label string) {
	s.End()

	s.cur = &step{label: label}
	s.paintActive("")
}

// Working starts a step that will take a while and says what it is doing.
//
// On a terminal the activity shows on the active line. Anywhere else it is
// written as a line of its own straight away: an install can sit for a minute,
// and a log with nothing in it is indistinguishable from a hang.
func (s *Steps) Working(label, activity string) {
	s.End()

	s.cur = &step{label: label, working: true}

	if s.live {
		s.paintActive(activity)

		return
	}

	if !s.quiet {
		fmt.Fprintln(s.out, s.header(s.sty.glyph(glyphPending, asciiPending, sgrDim), label, activity, false))
	}
}

// Pass records a check that succeeded.
func (s *Steps) Pass(text string) { s.add(stepRow{kind: rowPass, text: text}) }

// Warn records something that is not fatal but wants attention. remedy is the
// command that clears it, or "".
func (s *Steps) Warn(text, remedy string) {
	s.add(stepRow{kind: rowWarn, text: text, remedy: remedy})
}

// Fail records something the user has to fix. remedy is the command that
// clears it, or "".
func (s *Steps) Fail(text, remedy string) {
	s.add(stepRow{kind: rowFail, text: text, remedy: remedy})
}

// Note records a neutral row: skipped, unchanged, informational.
func (s *Steps) Note(text string) { s.add(stepRow{kind: rowNote, text: text}) }

// Plan records something that is about to happen.
func (s *Steps) Plan(text string) { s.add(stepRow{kind: rowPlan, text: text}) }

// Detail hangs a dim line under the row before it: a cause, a reason, a path.
func (s *Steps) Detail(text string) {
	if s.cur == nil || len(s.cur.rows) == 0 {
		return
	}

	last := &s.cur.rows[len(s.cur.rows)-1]
	last.details = append(last.details, text)
}

func (s *Steps) add(row stepRow) {
	if s.cur == nil {
		s.cur = &step{}
	}

	s.cur.rows = append(s.cur.rows, row)
	s.paintActive(row.text)
}

// End closes the step in progress. A step whose rows all passed folds to one
// line; one with a warning or a failure stays open and shows those rows only.
// Calling End with no step open does nothing, so it is safe to defer.
func (s *Steps) End() {
	if s.cur == nil {
		return
	}

	st := s.cur
	s.cur = nil
	s.clearActive()

	// A step that recorded nothing has not passed. One that was working was
	// cut off by whatever came next and is dropped; one that was only opened
	// (a section whose checks were all skipped) is shown as not checked.
	if len(st.rows) == 0 {
		if !st.working && !s.quiet && st.label != "" {
			fmt.Fprintln(s.out, s.header(s.markFor(rowNote), st.label, "", false))
		}

		return
	}

	worst := st.worst()

	if s.quiet {
		s.writeQuiet(st)

		return
	}

	if worst == rowPass || worst == rowNote {
		fmt.Fprintln(s.out, s.header(s.markFor(worst), st.label, st.summary(), false))

		return
	}

	// What passed stays on the header line, dim: "which key is this?" is
	// context for the row underneath, and it costs no extra line.
	fmt.Fprintln(s.out, s.header(s.markFor(worst), st.label, st.passed(), true))

	for _, row := range st.rows {
		if row.kind == rowWarn || row.kind == rowFail {
			s.writeRow(row)
		}
	}
}

// Done closes the step as passed with a summary the caller wrote, in place of
// one built from the rows.
func (s *Steps) Done(summary string) {
	if s.cur == nil {
		return
	}

	if s.cur.worst() == rowWarn || s.cur.worst() == rowFail {
		s.End()

		return
	}

	st := s.cur
	s.cur = nil
	s.clearActive()

	if !s.quiet {
		fmt.Fprintln(s.out, s.header(s.markFor(rowPass), st.label, summary, false))
	}
}

// EndOpen closes the step and shows every row. For steps whose rows are the
// answer the user came for: the files that were written, the plan about to run.
func (s *Steps) EndOpen() {
	if s.cur == nil {
		return
	}

	st := s.cur
	s.cur = nil
	s.clearActive()

	if s.quiet {
		s.writeQuiet(st)

		return
	}

	worst := st.worst()
	fmt.Fprintln(s.out, s.header(s.markFor(worst), st.label, "", worst == rowWarn || worst == rowFail))

	for _, row := range st.rows {
		s.writeRow(row)
	}
}

// Finish closes the step called label with a summary, whether or not Working
// opened it first. The two halves of a long-running step arrive as separate
// events, and the second must answer the first instead of starting again.
func (s *Steps) Finish(label, summary string) {
	if s.cur == nil || s.cur.label != label {
		s.End()
		s.cur = &step{label: label}
	}

	s.Done(summary)
}

// Line writes a finished one-line step.
func (s *Steps) Line(label, summary string) {
	s.Begin(label)
	s.Done(summary)
}

// Close ends the run however it ended, and is what a command defers.
//
// A step with rows is written out: they are findings, and an error that
// follows them should not erase them. A step with none was still working when
// the command returned, so it is dropped — reporting it as passed would be a
// lie, and the error that is about to print says what happened to it.
func (s *Steps) Close() {
	if s.cur != nil && len(s.cur.rows) == 0 {
		s.cur = nil
		s.clearActive()

		return
	}

	s.End()
}

// Writer returns a writer onto the same stream that clears the active line
// before anything is written through it. Hand it to whatever else has to
// print while a step is open: a subprocess, a prompt.
func (s *Steps) Writer() io.Writer { return stepsWriter{s} }

type stepsWriter struct{ steps *Steps }

func (w stepsWriter) Write(p []byte) (int, error) {
	w.steps.clearActive()

	return w.steps.out.Write(p)
}

// Live reports whether the active step is being shown in place, which is the
// one thing a caller may need to know: whether to print its own progress.
func (s *Steps) Live() bool { return s.live }

// Break clears the active line so that something else can write to the same
// stream: a prompt, a subprocess, an error. The step stays open.
func (s *Steps) Break() { s.clearActive() }

func (st *step) worst() rowKind {
	worst := rowPass
	if len(st.rows) > 0 {
		worst = st.rows[0].kind
	}

	for _, row := range st.rows {
		switch {
		case row.kind == rowFail:
			return rowFail
		case row.kind == rowWarn:
			worst = rowWarn
		case row.kind == rowPass && worst != rowWarn:
			worst = rowPass
		}
	}

	return worst
}

// summary is the folded form of a step: what its rows said, in one line.
func (st *step) summary() string {
	parts := make([]string, 0, len(st.rows))

	for _, row := range st.rows {
		parts = append(parts, row.text)
	}

	return strings.Join(parts, " · ")
}

// passed is the summary of an open step: only what went well, since the rows
// that did not are listed underneath.
func (st *step) passed() string {
	parts := make([]string, 0, len(st.rows))

	for _, row := range st.rows {
		if row.kind == rowPass {
			parts = append(parts, row.text)
		}
	}

	return strings.Join(parts, " · ")
}

func (s *Steps) markFor(kind rowKind) string {
	switch kind {
	case rowFail:
		return s.sty.glyph(glyphFailure, asciiFailure, sgrRed)
	case rowWarn:
		return s.sty.glyph(glyphWarning, asciiWarning, sgrYellow)
	case rowNote:
		return s.sty.glyph(glyphNote, asciiNote, sgrDim)
	case rowPlan:
		return s.sty.glyph(glyphStep, asciiStep, sgrDim)
	default:
		return s.sty.glyph(glyphSuccess, asciiSuccess, sgrGreen)
	}
}

// markWidth is how many columns a marker takes. The ASCII stand-in for a
// success is "ok", two columns, so every marker is padded to match it and the
// labels stay in one column whichever vocabulary is in use.
func (s *Steps) markWidth() int {
	if s.sty.unicode {
		return 1
	}

	return 2
}

func (s *Steps) padMark(mark string, visible int) string {
	return mark + strings.Repeat(" ", s.markWidth()-visible+1)
}

func (s *Steps) header(mark, label, summary string, attention bool) string {
	visible := utf8.RuneCountInString(stripSGR(mark))
	prefix := s.padMark(mark, visible)

	if attention {
		label = s.sty.Bold(label)
	}

	if summary == "" {
		return prefix + label
	}

	plain := utf8.RuneCountInString(stripSGR(label))

	pad := labelWidth - plain
	if pad < 0 {
		pad = 0
	}

	used := s.markWidth() + 1 + plain + pad + 2

	// Only a terminal has a width worth cutting to; a log keeps the whole line.
	if s.live {
		summary = truncate(summary, s.width-used)
	}

	return prefix + label + strings.Repeat(" ", pad+2) + s.sty.Dim(summary)
}

func (s *Steps) rail() string {
	return s.sty.glyph(glyphRail, asciiRail, sgrDim) + strings.Repeat(" ", s.markWidth()+1)
}

func (s *Steps) writeRow(row stepRow) {
	rail := s.rail()

	fmt.Fprintln(s.out, rail+s.padMark(s.markFor(row.kind), utf8.RuneCountInString(stripSGR(s.markFor(row.kind))))+row.text)

	indent := strings.Repeat(" ", s.markWidth()+1)

	if row.remedy != "" {
		fmt.Fprintln(s.out, rail+indent+s.sty.glyph(glyphStep, asciiStep, sgrCyan)+" "+s.sty.Accent(row.remedy))
	}

	for _, detail := range row.details {
		fmt.Fprintln(s.out, rail+indent+s.sty.Dim(detail))
	}
}

// writeQuiet is the --quiet form: no headers, no confirmations, only the rows
// that report something wrong, in the flat layout scripts already parse.
func (s *Steps) writeQuiet(st *step) {
	for _, row := range st.rows {
		var line string

		switch row.kind {
		case rowFail:
			line = s.sty.Failure(row.text)
		case rowWarn:
			line = s.sty.Warning(row.text)
		default:
			continue
		}

		fmt.Fprintln(s.out, "  "+line)

		if row.remedy != "" {
			fmt.Fprintln(s.out, "    "+s.sty.glyph(glyphStep, asciiStep, sgrCyan)+" "+s.sty.Accent(row.remedy))
		}

		for _, detail := range row.details {
			fmt.Fprintln(s.out, "    "+s.sty.Dim(detail))
		}
	}
}

// paintActive shows the step in progress on one line and leaves the cursor on
// it. Only on a terminal; everywhere else a step is silent until it ends.
func (s *Steps) paintActive(activity string) {
	if !s.live || s.cur == nil || s.cur.label == "" {
		return
	}

	mark := s.sty.glyph(glyphActive, asciiActive, sgrBold)
	prefix := s.padMark(mark, 1)
	room := s.width - 1 - s.markWidth() - 1

	line := truncate(s.cur.label, room)
	if activity != "" {
		pad := labelWidth - utf8.RuneCountInString(s.cur.label)
		if pad < 0 {
			pad = 0
		}

		rest := room - utf8.RuneCountInString(s.cur.label) - pad - 2
		if rest > 3 {
			line = s.sty.Bold(s.cur.label) + strings.Repeat(" ", pad+2) + s.sty.Dim(truncate(activity, rest))
		}
	} else {
		line = s.sty.Bold(line)
	}

	// Carriage return and erase-line only. The line is cut to fit the
	// terminal, because a wrapped line cannot be erased this way.
	fmt.Fprint(s.out, "\r\x1b[2K"+prefix+line)
	s.painted = true
}

func (s *Steps) clearActive() {
	if !s.painted {
		return
	}

	fmt.Fprint(s.out, "\r\x1b[2K")
	s.painted = false
}

// truncate cuts text to at most max columns, ending in an ellipsis when it had
// to cut. Counted in runes: everything the CLI puts in a summary is narrow.
func truncate(text string, max int) string {
	if max <= 0 {
		return text
	}

	if utf8.RuneCountInString(text) <= max {
		return text
	}

	if max <= 1 {
		return "…"
	}

	runes := []rune(text)

	return strings.TrimRight(string(runes[:max-1]), " ") + "…"
}

// stripSGR removes the colour sequences paint adds, to measure what is left.
func stripSGR(text string) string {
	for {
		start := strings.Index(text, "\x1b[")
		if start < 0 {
			return text
		}

		end := strings.IndexByte(text[start:], 'm')
		if end < 0 {
			return text
		}

		text = text[:start] + text[start+end+1:]
	}
}
