/*
 * SPDX-FileCopyrightText: The jaas Authors
 * SPDX-License-Identifier: 0BSD
 */

package eval

import (
	"errors"
	"fmt"
	"strings"

	"github.com/google/go-jsonnet"
)

// MaxNestingDepth bounds how deeply Jsonnet source may nest before go-jsonnet
// parses it. go-jsonnet's parser is recursive descent with no depth limit of
// its own, and it costs about 2.9 KB of Go stack per bracket level: past
// roughly 345,000 levels the goroutine exceeds Go's 1 GB stack limit and the
// runtime ends the whole process with "fatal error: stack overflow", which no
// recover() can catch. A race-instrumented build needs about twenty times the
// stack per level.
//
// Hand-written and generated Jsonnet nests a few dozen levels deep, and
// go-jsonnet's evaluator already refuses to manifest a value nested deeper
// than its MaxStack (500 by default). A thousand levels leaves room for long
// local chains while keeping the parser's stack in the low megabytes.
const MaxNestingDepth = 1_000

// ErrNestingTooDeep reports Jsonnet source that nests deeper than
// MaxNestingDepth. The source is refused before go-jsonnet parses it.
var ErrNestingTooDeep = errors.New("jsonnet source nests too deeply")

// checkNesting returns an error wrapping ErrNestingTooDeep when src nests
// deeper than MaxNestingDepth. name labels the source in the message.
func checkNesting(name, src string) error {
	if nestingDepth(src, MaxNestingDepth) > MaxNestingDepth {
		return fmt.Errorf("%s: %w (more than %d levels)", name, ErrNestingTooDeep, MaxNestingDepth)
	}
	return nil
}

// checkOptionsNesting applies checkNesting to the code-valued bindings of
// opts, which go-jsonnet parses like any other source. String bindings and the
// JSON arrays applyTLAs builds from multi-value TLAs never nest.
func checkOptionsNesting(opts Options) error {
	for k, v := range opts.ExtCode {
		if err := checkNesting("ext-code "+k, v); err != nil {
			return err
		}
	}
	for k, v := range opts.TLACode {
		if err := checkNesting("tla-code "+k, v); err != nil {
			return err
		}
	}
	return nil
}

// nestingGuardImporter refuses imported files that nest deeper than
// MaxNestingDepth. go-jsonnet hands every file it reads to the parser, the
// entry file of EvaluateFile included, and all of them arrive through the
// importer, so this one wrapper covers library files, sourceRef artifacts and
// the entry file alike.
//
// go-jsonnet asks the same importer for importstr and importbin payloads,
// which it never parses. They are checked too, since the importer cannot tell
// the three apart; data nests nowhere near the bound, so in practice the check
// rejects only source built to exhaust the parser.
type nestingGuardImporter struct {
	inner jsonnet.Importer
}

func (g nestingGuardImporter) Import(importedFrom, importedPath string) (jsonnet.Contents, string, error) {
	contents, foundAt, err := g.inner.Import(importedFrom, importedPath)
	if err != nil {
		return contents, foundAt, err
	}
	if err := checkNesting(foundAt, contents.String()); err != nil {
		return jsonnet.Contents{}, "", err
	}
	return contents, foundAt, nil
}

// nestFrame is one open bracket of the source, or the top level.
type nestFrame struct {
	// open is the bracket that opened the frame: '[', '{', '(' or 0 for the
	// top level.
	open byte
	// pending counts the prefix constructs (local, assert, if, function,
	// error, import*, unary operators) still open in the frame's current
	// element. Each one makes go-jsonnet's parser recurse once more until the
	// element ends.
	pending int
	// binds holds, for every expression-level local or assert still waiting
	// for its ';', the value pending had just before it. A ',' inside local
	// binds or the closing ';' returns pending to that value plus one: the
	// bind values are siblings, while the local or assert itself still
	// encloses the expression that follows.
	binds []int
}

// nestingDepth estimates the deepest recursion go-jsonnet's parser reaches on
// src, counting each open bracket and each open prefix construct as one level.
// It lexes src the way go-jsonnet does, skipping comments, strings and text
// blocks, and stops as soon as the depth exceeds limit.
//
// The estimate never undercounts by more than a constant per element, so no
// input nests past the bound unnoticed: a construct whose extent the scanner
// cannot see stays counted until the enclosing element ends at a ',' or the
// enclosing bracket closes. Source that go-jsonnet would reject as malformed
// gets whatever estimate the scan produces; it never reaches the recursion
// this guards.
func nestingDepth(src string, limit int) int {
	frames := []nestFrame{{}}
	depth, peak := 0, 0
	// afterValue is true when the last token ends an operand, so an operator
	// that follows is binary; anywhere else an operator is unary.
	afterValue := false
	// elementStart is true right after '{' or ',' in an object, where local
	// and assert declare an object member instead of opening an expression.
	elementStart := false

	setPending := func(n int) {
		f := &frames[len(frames)-1]
		depth += n - f.pending
		f.pending = n
	}
	raise := func(n int) {
		depth += n
		peak = max(peak, depth)
	}

	for i := 0; i < len(src) && peak <= limit; {
		c := src[i]
		top := &frames[len(frames)-1]
		wasElementStart := elementStart
		elementStart = false

		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			elementStart = wasElementStart
			i++

		case c == '#' || strings.HasPrefix(src[i:], "//"):
			end := strings.IndexByte(src[i:], '\n')
			if end < 0 {
				return peak
			}
			elementStart = wasElementStart
			i += end + 1

		case strings.HasPrefix(src[i:], "/*"):
			end := strings.Index(src[i+2:], "*/")
			if end < 0 {
				return peak
			}
			elementStart = wasElementStart
			i += 2 + end + 2

		case strings.HasPrefix(src[i:], "|||"):
			// A text block ends at the first line that starts, after
			// horizontal whitespace, with "|||". go-jsonnet ends it at the
			// first line lacking the block's indentation, which that line
			// must then begin with "|||" — never earlier than this scan.
			next, ok := skipTextBlock(src, i+3)
			if !ok {
				return peak
			}
			i = next
			afterValue = true

		case c == '"' || c == '\'':
			next, ok := skipQuoted(src, i+1, c)
			if !ok {
				return peak
			}
			i = next
			afterValue = true

		case c == '@' && i+1 < len(src) && (src[i+1] == '"' || src[i+1] == '\''):
			next, ok := skipVerbatim(src, i+2, src[i+1])
			if !ok {
				return peak
			}
			i = next
			afterValue = true

		case c == '[' || c == '{' || c == '(':
			frames = append(frames, nestFrame{open: c})
			raise(1)
			afterValue = false
			elementStart = c == '{'
			i++

		case c == ']' || c == '}' || c == ')':
			if len(frames) > 1 {
				depth -= 1 + top.pending
				frames = frames[:len(frames)-1]
			}
			afterValue = true
			i++

		case c == ',':
			if n := len(top.binds); n > 0 {
				setPending(top.binds[n-1] + 1)
			} else {
				setPending(0)
			}
			afterValue = false
			elementStart = top.open == '{'
			i++

		case c == ';':
			if n := len(top.binds); n > 0 {
				saved := top.binds[n-1]
				top.binds = top.binds[:n-1]
				setPending(saved + 1)
			}
			afterValue = false
			i++

		case c == '$':
			afterValue = true
			i++

		case isNestSymbol(c):
			j := i
			for j < len(src) && isNestSymbol(src[j]) &&
				!strings.HasPrefix(src[j:], "//") &&
				!strings.HasPrefix(src[j:], "/*") &&
				!strings.HasPrefix(src[j:], "|||") {
				j++
			}
			// go-jsonnet splits a run of operator symbols so that only its
			// first operator may be binary; every '!', '-', '+' or '~' after
			// that is a unary operator nesting one level deeper.
			run := src[i:j]
			if afterValue {
				run = run[1:]
			}
			if n := strings.Count(run, "!") + strings.Count(run, "-") +
				strings.Count(run, "+") + strings.Count(run, "~"); n > 0 {
				top.pending += n
				raise(n)
			}
			afterValue = false
			i = j

		case isIdentFirst(c):
			j := i + 1
			for j < len(src) && isIdentRest(src[j]) {
				j++
			}
			afterValue = false
			switch src[i:j] {
			case "local", "assert":
				if !wasElementStart {
					top.binds = append(top.binds, top.pending)
				}
				top.pending++
				raise(1)
			case "if", "function", "error", "import", "importstr", "importbin":
				top.pending++
				raise(1)
			case "then", "else", "for", "in", "tailstrict":
			default:
				afterValue = true
			}
			i = j

		case c >= '0' && c <= '9':
			j := i + 1
			for j < len(src) {
				d := src[j]
				if (d == '+' || d == '-') && (src[j-1] == 'e' || src[j-1] == 'E') {
					j++
					continue
				}
				if !isIdentRest(d) && d != '.' {
					break
				}
				j++
			}
			afterValue = true
			i = j

		default:
			i++
		}
	}
	return peak
}

// skipQuoted returns the index after the closing quote of a string whose body
// starts at i, honouring backslash escapes.
func skipQuoted(src string, i int, quote byte) (int, bool) {
	for i < len(src) {
		switch src[i] {
		case '\\':
			i += 2
		case quote:
			return i + 1, true
		default:
			i++
		}
	}
	return 0, false
}

// skipVerbatim returns the index after the closing quote of a verbatim string
// (@"..." or @'...') whose body starts at i; a doubled quote is an escape.
func skipVerbatim(src string, i int, quote byte) (int, bool) {
	for i < len(src) {
		if src[i] != quote {
			i++
			continue
		}
		if i+1 < len(src) && src[i+1] == quote {
			i += 2
			continue
		}
		return i + 1, true
	}
	return 0, false
}

// skipTextBlock returns the index after the "|||" that terminates a text block
// whose header ends at i.
func skipTextBlock(src string, i int) (int, bool) {
	for {
		nl := strings.IndexByte(src[i:], '\n')
		if nl < 0 {
			return 0, false
		}
		i += nl + 1
		line := strings.TrimLeft(src[i:], " \t")
		if strings.HasPrefix(line, "|||") {
			return len(src) - len(line) + 3, true
		}
	}
}

func isNestSymbol(c byte) bool {
	switch c {
	case '!', ':', '~', '+', '-', '&', '|', '^', '=', '<', '>', '*', '/', '%':
		return true
	}
	return false
}

func isIdentFirst(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isIdentRest(c byte) bool {
	return isIdentFirst(c) || (c >= '0' && c <= '9')
}
