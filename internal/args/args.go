// Package args parses a shell-style argument string into a slice of tokens,
// honouring single and double quotes and backslash escapes. Unlike a POSIX
// shell, a backslash escapes the next rune even inside single quotes, so a
// literal backslash inside single quotes must be doubled (write '\\d+' for
// the regex \d+).
package args

import (
	"fmt"
	"strings"
)

// SyntaxError reports a quoting fault by where it is, never by the input's
// text, which can hold a credential pasted into the wrong setting.
type SyntaxError struct {
	// Problem is "unterminated \" quote", "unterminated ' quote" or
	// "trailing backslash".
	Problem string
	// Byte is the 1-based byte offset of the unmatched opening quote or the
	// trailing backslash.
	Byte int
}

func (e *SyntaxError) Error() string {
	return fmt.Sprintf("%s at byte %d", e.Problem, e.Byte)
}

type parser struct {
	args      []string
	current   strings.Builder
	quoteAt   int
	escapeAt  int
	quoteChar rune
	inQuote   bool
	escaped   bool
}

func (p *parser) flushToken() {
	if p.current.Len() > 0 {
		p.args = append(p.args, p.current.String())
		p.current.Reset()
	}
}

func (p *parser) step(at int, r rune) {
	if p.escaped {
		p.current.WriteRune(r)
		p.escaped = false
		return
	}
	if r == '\\' {
		p.escaped = true
		p.escapeAt = at
		return
	}
	switch {
	case p.inQuote:
		if r == p.quoteChar {
			p.inQuote = false
			p.quoteChar = 0
			return
		}
		p.current.WriteRune(r)
	case r == '"' || r == '\'':
		p.inQuote = true
		p.quoteChar = r
		p.quoteAt = at
	case r == ' ' || r == '\t':
		p.flushToken()
	default:
		p.current.WriteRune(r)
	}
}

// Parse splits a string into arguments respecting quotes (single and double).
// It returns a *SyntaxError if a quote is not terminated or a trailing
// backslash exists.
func Parse(input string) ([]string, error) {
	var p parser
	for i, r := range input {
		p.step(i, r)
	}
	if p.inQuote {
		return nil, &SyntaxError{Problem: fmt.Sprintf("unterminated %c quote", p.quoteChar), Byte: p.quoteAt + 1}
	}
	if p.escaped {
		return nil, &SyntaxError{Problem: "trailing backslash", Byte: p.escapeAt + 1}
	}
	p.flushToken()
	return p.args, nil
}
