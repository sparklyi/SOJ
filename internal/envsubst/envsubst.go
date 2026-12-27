// Package envsubst expands ${NAME} and ${NAME:-default} references in
// configuration files against the process environment.
//
// It exists as its own package because both the runtime configuration and the
// language catalog use the same file contract: a value may name an environment
// variable, and a reference without a default must resolve. Keeping one
// implementation keeps the two files' semantics identical.
package envsubst

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
)

// refPattern matches ${NAME} and ${NAME:-default}.
var refPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:-([^}]*))?\}`)

// refAtStart matches a reference only at the start of its input, so the lexer
// does not scan the rest of the line for every $ in a plain scalar.
var refAtStart = regexp.MustCompile(`^` + refPattern.String())

// Expand replaces ${NAME} and ${NAME:-default} with environment values.
//
// A reference without a default must resolve to a non-empty value; anything
// else is collected and reported, so a missing secret stops the process
// instead of starting it with an empty one. Comments are left alone: a
// placeholder written in a comment documents the file, it does not configure
// it.
func Expand(data string) (string, error) {
	var missing []string
	var expanded strings.Builder
	var lex yamlLexState
	expanded.Grow(len(data))

	for _, line := range strings.SplitAfter(data, "\n") {
		code, comment := splitComment(line, &lex)
		expanded.WriteString(refPattern.ReplaceAllStringFunc(code, func(ref string) string {
			match := refPattern.FindStringSubmatch(ref)
			if value, ok := os.LookupEnv(match[1]); ok && value != "" {
				return value
			}
			if match[2] != "" {
				return match[3]
			}
			missing = append(missing, match[1])
			return ref
		}))
		expanded.WriteString(comment)
	}

	if len(missing) == 0 {
		return expanded.String(), nil
	}
	slices.Sort(missing)
	return "", fmt.Errorf("undefined environment variable(s): %s", strings.Join(slices.Compact(missing), ", "))
}

// splitComment splits a line into the part the loader expands and a trailing
// comment. As in YAML, a comment starts at a # outside quotes that is at the
// start of the line or preceded by whitespace, so a # inside a plain scalar
// such as prefix#value is part of the value.
type yamlLexState struct {
	quote              byte
	flowDepth          int
	blockScalar        bool
	blockParentIndent  int
	blockContentIndent int
}

func splitComment(line string, state *yamlLexState) (code, comment string) {
	if state.blockScalar {
		indent, blank := lineIndent(line)
		if blank {
			return line, ""
		}
		if state.blockContentIndent == 0 && indent > state.blockParentIndent {
			state.blockContentIndent = indent
			return line, ""
		}
		if state.blockContentIndent > 0 && indent >= state.blockContentIndent {
			return line, ""
		}
		state.blockScalar = false
		state.blockParentIndent = 0
		state.blockContentIndent = 0
	}

	code, comment = line, ""
	for i := 0; i < len(line); i++ {
		if line[i] == '$' {
			if match := refAtStart.FindStringIndex(line[i:]); match != nil {
				i += match[1] - 1
				continue
			}
		}
		switch c := line[i]; {
		case state.quote != 0:
			if c == '\\' && state.quote == '"' {
				i++
				continue
			}
			if c == state.quote {
				if state.quote == '\'' && i+1 < len(line) && line[i+1] == '\'' {
					i++
					continue
				}
				state.quote = 0
			}
		case (c == '"' || c == '\'') && startsQuotedScalar(line, i, state.flowDepth):
			state.quote = c
		case (c == '[' || c == '{') && startsFlowCollection(line, i, state.flowDepth):
			state.flowDepth++
		case (c == ']' || c == '}') && state.flowDepth > 0:
			state.flowDepth--
		case c == '#' && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t'):
			code, comment = line[:i], line[i:]
			i = len(line)
		}
	}
	// A header inside an open quote is quoted text, not a block scalar.
	if state.quote != 0 {
		return code, comment
	}
	if indent, explicit, ok := blockScalarHeader(code); ok {
		state.blockScalar = true
		state.blockParentIndent = indent
		state.blockContentIndent = 0
		if explicit > 0 {
			state.blockContentIndent = indent + explicit
		}
	}
	return code, comment
}

// startsFlowCollection reports whether an opening bracket begins a collection
// rather than appearing as content inside a plain scalar.

func startsFlowCollection(line string, i, flowDepth int) bool {
	prefix := strings.TrimRight(line[:i], " \t")
	if prefix == "" {
		return true
	}
	if flowDepth > 0 {
		switch prefix[len(prefix)-1] {
		case ',', '[', '{':
			return true
		}
	}
	if colon := strings.LastIndexByte(prefix, ':'); colon >= 0 && onlyNodeProperties(prefix[colon+1:]) {
		return true
	}
	fields := strings.Fields(prefix)
	if len(fields) > 0 && (fields[0] == "-" || fields[0] == "?") && onlyNodeProperties(strings.Join(fields[1:], " ")) {
		return true
	}
	return false
}

func onlyNodeProperties(text string) bool {
	for _, token := range strings.Fields(text) {
		if token[0] != '&' && token[0] != '!' {
			return false
		}
	}
	return true
}

func lineIndent(line string) (indent int, blank bool) {
	line = strings.TrimRight(line, "\r\n")
	for indent < len(line) && line[indent] == ' ' {
		indent++
	}
	return indent, strings.TrimSpace(line[indent:]) == ""
}

// blockScalarHeader reports whether code opens a block scalar. It returns the
// indentation of the owning node and the explicit indentation indicator (0 when
// absent). With an indicator, content starts at parent indent + indicator, so a
// shallower line is a comment or the end of the scalar, not content.
func blockScalarHeader(code string) (parent, explicit int, ok bool) {
	line := strings.TrimRight(code, "\r\n \t")
	marker := strings.LastIndexAny(line, "|>")
	if marker < 0 || (marker > 0 && line[marker-1] != ' ' && line[marker-1] != '\t') {
		return 0, 0, false
	}
	indicators := line[marker+1:]
	if !validBlockScalarIndicators(indicators) {
		return 0, 0, false
	}
	explicit = explicitBlockIndent(indicators)
	prefix := strings.TrimRight(line[:marker], " \t")
	if prefix != "" {
		if colon := strings.LastIndexByte(prefix, ':'); colon >= 0 && onlyNodeProperties(prefix[colon+1:]) {
			return mappingIndent(line), explicit, true
		}
		fields := strings.Fields(prefix)
		if len(fields) > 0 && (fields[0] == "-" || fields[0] == "?") && onlyNodeProperties(strings.Join(fields[1:], " ")) {
			indent, _ := lineIndent(line)
			return indent, explicit, true
		}
	} else {
		indent, _ := lineIndent(line)
		return indent, explicit, true
	}
	return 0, 0, false
}

// explicitBlockIndent returns the digit of a block scalar indentation indicator
// such as 2 in "|2" or "|+2", or 0 when there is none.
func explicitBlockIndent(indicators string) int {
	for i := 0; i < len(indicators); i++ {
		if indicators[i] >= '1' && indicators[i] <= '9' {
			return int(indicators[i] - '0')
		}
	}
	return 0
}

// mappingIndent returns the column of the mapping that owns a key on line. For
// "- key: |" the mapping starts at the key, after the sequence dashes, so a
// comment at the key's column is not block content.
func mappingIndent(line string) int {
	column, _ := lineIndent(line)
	rest := line[column:]
	for strings.HasPrefix(rest, "- ") || strings.HasPrefix(rest, "-\t") {
		skip := 1
		for skip < len(rest) && (rest[skip] == ' ' || rest[skip] == '\t') {
			skip++
		}
		column += skip
		rest = rest[skip:]
	}
	return column
}

func validBlockScalarIndicators(indicators string) bool {
	if indicators == "" || indicators == "+" || indicators == "-" {
		return true
	}
	if len(indicators) == 1 && indicators[0] >= '1' && indicators[0] <= '9' {
		return true
	}
	return len(indicators) == 2 &&
		((indicators[0] >= '1' && indicators[0] <= '9' && (indicators[1] == '+' || indicators[1] == '-')) ||
			((indicators[0] == '+' || indicators[0] == '-') && indicators[1] >= '1' && indicators[1] <= '9'))
}

// isBlank reports whether line[i] is a space or tab.
func isBlank(line string, i int) bool {
	return i >= 0 && i < len(line) && (line[i] == ' ' || line[i] == '\t')
}

// startsQuotedScalar reports whether quote opens a YAML scalar at this position.
// Quote characters inside plain scalars (for example, the apostrophe in "it's")
// are ordinary content and must not hide a later comment.
func startsQuotedScalar(line string, i, flowDepth int) bool {
	// Without whitespace, only a flow delimiter can directly precede a quoted
	// scalar. This fast path also avoids rescanning long plain-scalar tokens for
	// every apostrophe they contain.
	if i > 0 && !isBlank(line, i-1) {
		switch line[i-1] {
		case ',':
			return flowDepth > 0
		case '[', '{':
			return startsFlowCollection(line, i-1, flowDepth)
		case ':':
			return flowDepth > 0
		default:
			return false
		}
	}

	for i--; isBlank(line, i); i-- {
	}
	if i < 0 {
		return true
	}
	switch line[i] {
	case ',':
		return flowDepth > 0
	case '[', '{':
		return startsFlowCollection(line, i, flowDepth)
	case ':':
		return isBlank(line, i+1)
	case '-':
		return isBlank(line, i+1) && (i == 0 || isBlank(line, i-1))
	case '?':
		return isBlank(line, i+1) && (i == 0 || isBlank(line, i-1) ||
			(flowDepth > 0 && (line[i-1] == '[' || line[i-1] == '{' || line[i-1] == ',')))
	}

	// YAML node properties can precede a quoted scalar, for example
	// `&label "value"` or `!!str "value"`. Skip those property tokens
	// before deciding whether the quote starts the scalar.
	for {
		end := i + 1
		for i >= 0 && !isBlank(line, i) {
			i--
		}
		property := line[i+1 : end]
		if property[0] != '&' && property[0] != '!' {
			return false
		}
		for i >= 0 && isBlank(line, i) {
			i--
		}
		if i < 0 {
			return true
		}
		switch line[i] {
		case ',':
			return flowDepth > 0
		case '[', '{':
			return startsFlowCollection(line, i, flowDepth)
		case ':':
			return isBlank(line, i+1)
		case '-':
			return isBlank(line, i+1) && (i == 0 || isBlank(line, i-1))
		case '?':
			return isBlank(line, i+1) && (i == 0 || isBlank(line, i-1) ||
				(flowDepth > 0 && (line[i-1] == '[' || line[i-1] == '{' || line[i-1] == ',')))
		}
	}
}
