//go:build darwin || linux

package cgotools

import (
	"bytes"
	"regexp"
	"runtime"
	"strings"
)

// A header request can change selection without changing any file in a
// dependency report, e.g. an earlier -I directory or __has_include. Only
// retain calls for which all possible names can be enumerated. Inspect
// inactive branches too, so no expression evaluator is needed.
type headerRequests struct {
	names      []headerName
	defines    map[string][]string
	conditions []string
	aliases    map[string]bool
}

type headerName struct {
	name   string
	quoted bool
	macro  bool
}

var (
	ppFalseInclude = regexp.MustCompile("^[(][ \t]*[A-Za-z_][A-Za-z_0-9]*[ \t]*[)][ \t]+0$")
	ppPrefix       = regexp.MustCompile("^[(][ \t]*([A-Za-z_][A-Za-z_0-9]*)[ \t]*[)][ \t]*([A-Za-z_][A-Za-z_0-9]*)[ \t]*##[ \t]*([A-Za-z_][A-Za-z_0-9]*)$")
	ppSplice       = regexp.MustCompile("\\\\[ \t\v\f]*\n")
	ppIdentifier   = regexp.MustCompile("^[a-zA-Z_][a-zA-Z0-9_]*")
	ppLiteral      = regexp.MustCompile("^[A-Za-z0-9_+./-]+$")
	ppTokens       = regexp.MustCompile("[a-zA-Z_][a-zA-Z0-9_]*|##")
	ppIncludeOp    = regexp.MustCompile("^[(][ \t\v\f]*(<[^>]+>|\"[^\"]+\")[ \t\v\f]*[)]")
)

func parseHeaderName(text string) (headerName, bool) {
	if len(text) < 3 {
		return headerName{}, false
	}
	quoted := text[0] == '"' && text[len(text)-1] == '"'
	if !quoted && (text[0] != '<' || text[len(text)-1] != '>') {
		return headerName{}, false
	}
	name := text[1 : len(text)-1]
	return headerName{name: name, quoted: quoted}, ppLiteral.MatchString(name) && !strings.Contains(name, "//")
}

func containsIncludeOperator(text string) bool {
	return strings.Contains(text, "__has_include") || strings.Contains(text, "__has_embed")
}

func (h *headerRequests) directive(line string) bool {
	line = trimCPP(line)
	if !strings.HasPrefix(line, "#") {
		return true
	}
	line = trimCPP(line[1:])
	kind := ppIdentifier.FindString(line)
	body := trimCPP(line[len(kind):])
	switch kind {
	case "include", "include_next", "import":
		if header, ok := parseHeaderName(body); ok {
			h.names = append(h.names, header)
			return true
		}
		if body == "" || ppIdentifier.FindString(body) != body {
			return false
		}
		h.names = append(h.names, headerName{name: body, macro: true})
	case "embed":
		return false
	case "define":
		key := ppIdentifier.FindString(body)
		// Apple SDK headers supply a zero-valued fallback for older
		// compilers. It cannot introduce an indirect file lookup.
		if runtime.GOOS == "darwin" && key == "__has_include" && ppFalseInclude.MatchString(trimCPP(body[len(key):])) {
			return true
		}
		if key == "" || containsIncludeOperator(key) {
			return false
		}
		value := trimCPP(body[len(key):])
		h.defines[key] = append(h.defines[key], value)
		if value == "__has_include" {
			h.aliases[key] = true
		} else if containsIncludeOperator(value) {
			return false
		}
	case "if", "elif":
		h.conditions = append(h.conditions, body)
	case "pragma":
		// #pragma GCC dependency can read a file outside the include list.
		// push_macro and pop_macro only restore definitions already in
		// the union, even if they appear in an inactive branch.
		if strings.Contains(body, "dependency") {
			return false
		}
	case "", "elifdef", "elifndef", "endif", "else", "ifdef", "ifndef", "line", "error", "warning", "undef", "ident":
	default:
		return false
	}
	return true
}

func trimCPP(text string) string {
	return strings.Trim(text, " \t\v\f")
}

// Splicing precedes comment handling. A multiline comment counts as
// whitespace even if it hides a newline between # and include.
func scanHeaderRequests(data []byte) *headerRequests {
	if bytes.IndexByte(data, 0) >= 0 || bytes.Contains(data, []byte("??/")) ||
		bytes.Contains(data, []byte("??=")) || bytes.Contains(data, []byte("%:")) {
		return nil
	}
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	if bytes.IndexByte(data, '\r') >= 0 {
		data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
		data = bytes.ReplaceAll(data, []byte("\n\r"), []byte("\n"))
		data = bytes.ReplaceAll(data, []byte("\r"), []byte("\n"))
	}
	if bytes.IndexByte(data, '\\') >= 0 {
		data = ppSplice.ReplaceAll(data, nil)
	}
	if bytes.Contains(data, []byte("%:")) || bytes.Contains(data, []byte(`\U`)) || bytes.Contains(data, []byte(`\u`)) {
		return nil
	}
	if runtime.GOOS == "darwin" && (bytes.Contains(data, []byte("__TIME__")) || bytes.Contains(data, []byte("__DATE__")) || bytes.Contains(data, []byte("__TIMESTAMP__"))) {
		return nil
	}
	h := &headerRequests{defines: make(map[string][]string), aliases: make(map[string]bool)}
	line := make([]byte, 0, 180)
	for i := 0; i < len(data); {
		ch := data[i]
		i++
		switch {
		case ch == '\n':
			if !h.directive(string(line)) {
				return nil
			}
			line = line[:0]
		case ch == '/' && i < len(data) && data[i] == '/':
			n := bytes.IndexByte(data[i:], '\n')
			if n < 0 {
				i = len(data)
			} else {
				i += n
			}
		case ch == '/' && i < len(data) && data[i] == '*':
			n := bytes.Index(data[i+1:], []byte("*/"))
			if n < 0 {
				return nil
			}
			i += n + 3
			line = append(line, ' ')
		case ch == '"' || ch == '\'':
			if ch == '"' && len(line) > 0 && line[len(line)-1] == 'R' {
				return nil
			}
			start := i - 1
			for i < len(data) && data[i] != ch && data[i] != '\n' {
				if data[i] == '\\' {
					i++
				}
				i++
			}
			if i >= len(data) || data[i] != ch {
				return nil
			}
			i++
			line = append(line, data[start:i]...)
		default:
			line = append(line, ch)
		}
	}
	if !h.directive(string(line)) {
		return nil
	}
	return h
}

const ppArg = `[ \t]*([A-Za-z_][A-Za-z_0-9]*)[ \t]*`

var (
	ppSuffix      = regexp.MustCompile(`^[(]` + ppArg + `[)][ \t]*[(]` + ppArg + "##" + ppArg + `[)]$`)
	ppWidthOutput = regexp.MustCompile(`^INT([0-9]+|__WCHAR_WIDTH__)_MAX$`)
	ppDefinedOnly = regexp.MustCompile(`^!?[ \t]*defined[ \t]*\([ \t]*[A-Za-z_][a-zA-Z0-9_]*[ \t]*\)$`)
	ppWidthTest   = regexp.MustCompile(`^__WCHAR_MAX__[ \t]*==[ \t]*__INTN_MAX[ \t]*\([ \t]*__WCHAR_WIDTH__[ \t]*\)$`)
	ppWidthLimit  = regexp.MustCompile(`^\(n\)\s*__stdint_join3\(\s*INT,\s*n,\s*_MAX\s*\)$`)
	ppDecimal     = regexp.MustCompile(`^[0-9]+[Ll]*$`)
	ppIntLiteral  = regexp.MustCompile(`^(INT[0-9]+_C)\(\s*[0-9]+\s*\)$`)
	ppIntSuffix   = regexp.MustCompile(`^\(v\)\s*__int_c\(v,\s*(__int[0-9]+_c_suffix|__INT[0-9]+_C_SUFFIX__)\)$`)
	ppIntSimple   = regexp.MustCompile(`^\(v\)\s*(?:v|\(v(?:\s*##\s*LL)?\))$`)
	ppIntBuiltin  = regexp.MustCompile(`^__INT[0-9]+_C_SUFFIX__$`)
	ppIntHelper   = regexp.MustCompile(`^\(v,\s*suffix\)\s*__int_c_join\(v,\s*suffix\)$`)
	ppIntJoin     = regexp.MustCompile(`^\(a,\s*b\)\s*a\s*##\s*b$`)
	ppWidthJoin   = regexp.MustCompile(`^\(a,\s*b,\s*c\)\s*a\s*##\s*b\s*##\s*c$`)
)

// Clang's stdint.h compares its built-in wchar limit with a name it
// constructs, e.g. INT32_MAX. Do not treat arbitrary token pasting as
// safe. Require the exact comparison and expansion, no local definitions
// of either built-in, and check every possible result of the paste.
func clangWidthCheck(operators map[string]bool, defines map[string][]string, visited map[string]bool) bool {
	if len(defines["__WCHAR_MAX__"]) != 0 || len(defines["__WCHAR_WIDTH__"]) != 0 {
		return false
	}
	if !allMatch(defines["__INTN_MAX"], ppWidthLimit) || !allMatch(defines["__stdint_join3"], ppWidthJoin) {
		return false
	}
	for name, values := range defines {
		if ppWidthOutput.MatchString(name) && !clangIntegerLimit(values, defines) && !simpleConditional(name, operators, defines, visited) {
			return false
		}
	}
	return true
}

func allMatch(values []string, pattern *regexp.Regexp) bool {
	for _, value := range values {
		if !pattern.MatchString(value) {
			return false
		}
	}
	return len(values) != 0
}

// Older Clang headers paste a decimal with a target-dependent suffix
// through a two-argument helper. Only the integer limit comparison may
// rely on this proof. A direct call to the helper can paste two names.
// Include alternative definitions from inactive SDK branches.
func clangIntegerLimit(values []string, defines map[string][]string) bool {
	if !allMatch(defines["__int_c"], ppIntHelper) || !allMatch(defines["__int_c_join"], ppIntJoin) {
		return false
	}
	for _, value := range values {
		if ppDecimal.MatchString(value) {
			continue
		}
		literal := ppIntLiteral.FindStringSubmatch(value)
		if literal == nil || len(defines[literal[1]]) == 0 {
			return false
		}
		for _, macro := range defines[literal[1]] {
			if ppIntSimple.MatchString(macro) {
				continue
			}
			match := ppIntSuffix.FindStringSubmatch(macro)
			if match == nil || !clangIntegerSuffix(match[1], defines) {
				return false
			}
		}
	}
	return true
}

func clangIntegerSuffix(name string, defines map[string][]string) bool {
	if ppIntBuiltin.MatchString(name) {
		return len(defines[name]) == 0
	}
	for _, value := range defines[name] {
		if !ppIntBuiltin.MatchString(value) || len(defines[value]) != 0 {
			return false
		}
	}
	return len(defines[name]) != 0
}

// pasteCandidates accepts a single parameter and one literal edge. As
// in libc's feature switches, PREFIX_##x can select only names beginning
// with PREFIX_. The SDK also uses integer suffixes, as in (x ## LL).
func pasteCandidates(definition string) func(string) bool {
	if m := ppPrefix.FindStringSubmatch(definition); m != nil && m[1] == m[3] && m[1] != m[2] {
		return func(name string) bool { return strings.HasPrefix(name, m[2]) }
	}
	if runtime.GOOS == "darwin" {
		if m := ppSuffix.FindStringSubmatch(definition); m != nil && m[1] == m[2] && m[1] != m[3] {
			return func(name string) bool { return strings.HasSuffix(name, m[3]) }
		}
	}
	return nil
}
