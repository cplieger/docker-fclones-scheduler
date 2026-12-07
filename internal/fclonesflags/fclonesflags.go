// Package fclonesflags holds the options of the pinned fclones, each with the
// operand its --help prints (flags.txt), which the wrapper's argument gates
// were reviewed against. The image build compares the pinned binary's help
// with it, so a new fclones release that adds or removes an option, or
// changes whether one reads a value, stops the build until it is reviewed.
package fclonesflags

import (
	_ "embed"
	"slices"
	"strings"
)

//go:embed flags.txt
var snapshot string

// Snapshot returns the committed "<command> <flag>[<operand>]" entries,
// sorted.
func Snapshot() []string {
	return parseList(snapshot)
}

// Options returns every flag spelling the committed snapshot lists for
// command, mapped to whether the flag reads its value from the next word
// when the value is not attached to it. It is empty for a command the
// snapshot does not list.
func Options(command string) map[string]bool {
	opts := map[string]bool{}
	for _, entry := range Snapshot() {
		cmd, option, _ := strings.Cut(entry, " ")
		if cmd != command {
			continue
		}
		flag, operand, separate := strings.Cut(option, " ")
		flag, _, _ = strings.Cut(flag, "=")
		flag, _, _ = strings.Cut(flag, "[")
		opts[flag] = separate && operand != ""
	}
	return opts
}

// parseList reads "<command> <flag>[<operand>]" entries one per line,
// skipping blank lines and "#" comments, and returns them sorted and
// deduplicated.
func parseList(text string) []string {
	var entries []string
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		entries = append(entries, strings.Join(strings.Fields(line), " "))
	}
	slices.Sort(entries)
	return slices.Compact(entries)
}
