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
	simpleDefine   = regexp.MustCompile("^-D[A-Za-z_][A-Za-z0-9_]*(=[A-Za-z0-9_]*)?$")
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
