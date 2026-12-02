package ui

import (
	"bytes"
	"strings"
	"testing"
)

func plainSteps(out *bytes.Buffer, opts StepsOptions) *Steps {
	return NewSteps(out, Styler{}, opts)
}

func TestStepsFoldAPassedStepToOneLine(t *testing.T) {
	var out bytes.Buffer

	steps := plainSteps(&out, StepsOptions{})
	steps.Begin("Credentials")
	steps.Pass("API key configured (test mode)")
	steps.Pass("key authenticates")
	steps.End()

	want := "ok Credentials     API key configured (test mode) · key authenticates\n"
	if got := out.String(); got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

func TestStepsOpenOnAttentionAndShowOnlyThoseRows(t *testing.T) {
	var out bytes.Buffer

	steps := plainSteps(&out, StepsOptions{})
	steps.Begin("Project")
	steps.Pass("nextjs project")
	steps.Fail("project manifest is missing", "reevit init")
	steps.Warn("checkout app is not running", "")
	steps.Detail("connection refused")
	steps.End()

	want := strings.Join([]string{
		"x  Project         nextjs project",
		"|   x  project manifest is missing",
		"|      > reevit init",
		"|   !  checkout app is not running",
		"|      connection refused",
		"",
	}, "\n")
	if got := out.String(); got != want {
		t.Fatalf("output =\n%s\nwant\n%s", got, want)
	}
}

func TestStepsWriteNothingUntilAStepEnds(t *testing.T) {
	var out bytes.Buffer

	steps := plainSteps(&out, StepsOptions{})
	steps.Begin("Credentials")
	steps.Pass("API key configured")

	if out.Len() != 0 {
		t.Fatalf("output = %q before End, want nothing: a log must not hold half a step", out.String())
	}
}

func TestStepsNeverEmitEscapesWhenNotLive(t *testing.T) {
	var out bytes.Buffer

	steps := plainSteps(&out, StepsOptions{})
	steps.Working("Install", "Installing dependencies (pnpm)…")
	steps.Finish("Install", "Dependencies installed (pnpm)")
	steps.Begin("Files")
	steps.Pass("lib/reevit.ts")
	steps.EndOpen()
	steps.Close()

	if strings.ContainsAny(out.String(), "\x1b\r") {
		t.Fatalf("output = %q, want no escape sequence or carriage return", out.String())
	}

	// The running line and the line that answers it are both in the log.
	for _, want := range []string{
		"o  Install         Installing dependencies (pnpm)…\n",
		"ok Install         Dependencies installed (pnpm)\n",
		"ok Files\n|   ok lib/reevit.ts\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output = %q, want it to contain %q", out.String(), want)
		}
	}
}

func TestStepsLiveRewritesOneLineAndNeverMovesUp(t *testing.T) {
	var out bytes.Buffer

	steps := plainSteps(&out, StepsOptions{Live: true, Width: 60})
	steps.Begin("Credentials")
	steps.Pass("API key configured (test mode)")
	steps.End()

	got := out.String()

	// Cursor-up (ESC [ n A) would rewrite lines the terminal may have wrapped.
	if strings.Contains(got, "A") && strings.Contains(got, "\x1b[1A") {
		t.Fatalf("output = %q, want no cursor-up", got)
	}

	if !strings.Contains(got, "\r\x1b[2K*  Credentials") {
		t.Fatalf("output = %q, want the active line painted in place", got)
	}

	if !strings.HasSuffix(got, "\r\x1b[2Kok Credentials     API key configured (test mode)\n") {
		t.Fatalf("output = %q, want the active line erased and replaced by the result", got)
	}

	if strings.Count(got, "\n") != 1 {
		t.Fatalf("output = %q, want exactly one finished line", got)
	}
}

func TestStepsLiveCutsTheActiveLineToTheTerminal(t *testing.T) {
	var out bytes.Buffer

	steps := plainSteps(&out, StepsOptions{Live: true, Width: 40})
	steps.Working("Install", strings.Repeat("very long activity ", 10))

	for _, frame := range strings.Split(out.String(), "\r\x1b[2K") {
		if n := len([]rune(frame)); n >= 40 {
			t.Fatalf("active line is %d columns, want under 40: a wrapped line cannot be erased", n)
		}
	}
}

func TestStepsWriterClearsTheActiveLineFirst(t *testing.T) {
	var out bytes.Buffer

	steps := plainSteps(&out, StepsOptions{Live: true, Width: 60})
	steps.Working("Install", "Installing…")

	before := out.Len()

	if _, err := steps.Writer().Write([]byte("npm warn\n")); err != nil {
		t.Fatal(err)
	}

	if got := out.String()[before:]; got != "\r\x1b[2Knpm warn\n" {
		t.Fatalf("foreign write = %q, want the active line erased before it", got)
	}
}

func TestStepsCloseDropsAStepThatNeverFinished(t *testing.T) {
	var out bytes.Buffer

	steps := plainSteps(&out, StepsOptions{})
	steps.Working("Install", "Installing…")
	steps.Close()

	if strings.Contains(out.String(), "ok Install") {
		t.Fatalf("output = %q, want an interrupted step never reported as passed", out.String())
	}
}

func TestStepsCloseKeepsFindings(t *testing.T) {
	var out bytes.Buffer

	steps := plainSteps(&out, StepsOptions{})
	steps.Begin("Project")
	steps.Fail("project manifest is missing", "reevit init")
	steps.Close()

	if !strings.Contains(out.String(), "project manifest is missing") {
		t.Fatalf("output = %q, want the finding kept when the run ends early", out.String())
	}
}

func TestStepsQuietKeepsOnlyWhatIsWrong(t *testing.T) {
	var out bytes.Buffer

	steps := plainSteps(&out, StepsOptions{Quiet: true, Live: true})
	steps.Line("Account", "Acme")
	steps.Begin("Project")
	steps.Pass("nextjs project")
	steps.Fail("project manifest is missing", "reevit init")
	steps.End()

	want := "  x project manifest is missing\n    > reevit init\n"
	if got := out.String(); got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

func TestStepsUnicodeUsesOneColumnMarkers(t *testing.T) {
	var out bytes.Buffer

	sty := New(Options{Env: []string{"LANG=en_US.UTF-8"}})
	steps := NewSteps(&out, sty, StepsOptions{})
	steps.Begin("Project")
	steps.Fail("project manifest is missing", "reevit init")
	steps.End()

	want := "✗ Project\n│  ✗ project manifest is missing\n│    → reevit init\n"
	if got := out.String(); got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

func TestStepsNeverReportAnEmptyStepAsPassed(t *testing.T) {
	var out bytes.Buffer

	steps := plainSteps(&out, StepsOptions{})

	// Opened and never given a row: every check in it was skipped.
	steps.Begin("Sandbox")
	// Working, then cut off by the next step.
	steps.Working("Install", "Installing…")
	steps.Begin("Files")
	steps.Pass("lib/reevit.ts")
	steps.End()

	got := out.String()

	if strings.Contains(got, "ok Sandbox") || strings.Contains(got, "ok Install") {
		t.Fatalf("output = %q, want no empty step reported as passed", got)
	}

	if !strings.Contains(got, "-  Sandbox\n") {
		t.Fatalf("output = %q, want the unchecked step marked as a note", got)
	}
}
