package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/Reevit-Platform/cli/internal/ui"
)

// `reevit trigger` with no event asks which one on a terminal. Anywhere else
// there is nobody to ask, so it has to stay the usage error it always was.
func TestTriggerWithoutAnEventIsAUsageErrorOffATerminal(t *testing.T) {
	resetFlags()
	t.Cleanup(resetFlags)

	var stdout, stderr bytes.Buffer

	err := ExecuteWith(context.Background(), []string{"trigger"}, strings.NewReader(""), &stdout, &stderr)
	if err == nil {
		t.Fatal("trigger with no event and no terminal succeeded, want a usage error")
	}

	if code := ExitCode(err); code != exitUsage {
		t.Fatalf("exit code = %d, want %d (usage)", code, exitUsage)
	}

	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want nothing", stdout.String())
	}
}

// init lists a plan, asks "Apply these changes?" about it and then changes the
// project. --quiet trims narration; it must not hide what is being agreed to.
func TestInitChecklistIgnoresQuiet(t *testing.T) {
	var out bytes.Buffer

	steps := loudStepsOf(&out, ui.Styler{})
	steps.Begin("Review")
	steps.Plan("pnpm add @reevit/node")
	steps.EndOpen()
	steps.Begin("Files")
	steps.Pass("lib/reevit.ts")
	steps.EndOpen()

	for _, want := range []string{"pnpm add @reevit/node", "lib/reevit.ts"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output = %q, want it to contain %q", out.String(), want)
		}
	}
}
