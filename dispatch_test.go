package main

import (
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/cplieger/go/slogx/capture"
)

// TestDispatch_unknownSubcommandOmitsOperand pins the refusal of an unknown
// container subcommand: exit 2 (usage error), the slot named by position,
// every accepted command listed, and the operand itself absent, since a
// secret expansion can land in the command slot (rule 10.2).
func TestDispatch_unknownSubcommandOmitsOperand(t *testing.T) {
	capture.SwapDefault(t, slog.Default())
	const canary = "canary-c7f3-secret"
	origArgs := os.Args
	t.Cleanup(func() { os.Args = origArgs })
	os.Args = []string{"fclones-wrapper", canary}
	t.Setenv("LOG_LEVEL", "info")

	var code int
	out := stderrOf(t, func() { code = dispatch() })

	if code != 2 {
		t.Errorf("dispatch() with an unknown subcommand = %d, want 2", code)
	}
	if strings.Contains(out, canary) {
		t.Errorf("stderr carries the rejected subcommand: %q", out)
	}
	var line string
	for l := range strings.Lines(out) {
		if strings.Contains(l, `msg="unknown subcommand"`) {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("stderr = %q, want an unknown subcommand record", out)
	}
	for _, want := range []string{"level=ERROR", "position=1", `valid="daemon, scan, health"`, "outcome=bad_subcommand"} {
		if !strings.Contains(line, want) {
			t.Errorf("unknown subcommand record = %q, want %s", line, want)
		}
	}
}
