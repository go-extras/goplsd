package reminder

import (
	"path/filepath"
	"slices"
	"strings"
)

// command is a simple command of a shell line, such as grep with its words.
type command struct {
	words []word
	dir   string // the working directory, or "" if it is not known
	input bool   // It reads the output of another command or a redirected file.
}

// word is one argument without its quotes.
type word struct {
	text string
	// open says that the shell replaces a part of the word, for example a
	// variable. Its text is not what the command gets.
	open bool
}

// parseShell finds the simple commands of a line. It knows the parts of the
// shell language that agents use for look-ups, and is no complete parser: a
// construct that it does not know only costs a reminder.
func parseShell(line string, now shell) []command {
	var commands []command
	var words []word
	piped := false
	list := now // the state before a list of commands such as a && b
	type subshell struct{ parent, list shell }
	var parents []subshell
	finish := func(pipe bool) {
		words = withoutKeyword(words)
		if len(words) != 0 && !piped && !pipe {
			now = now.run(words) // Each part of a pipe runs in a shell of its own.
		}
		words = withoutPrefix(words)
		if len(words) != 0 {
			if words[0].text == "cd" && !piped && !pipe {
				now.dir = now.changeDirectory(words[1:])
			} else {
				commands = append(commands, command{words: words, dir: now.dir, input: piped})
			}
		}
		words, piped = nil, pipe
	}
	for len(line) != 0 {
		switch c := line[0]; {
		case c == ' ' || c == '\t' || c == '\r':
			line = line[1:]
		case strings.HasPrefix(line, "\\\n"):
			line = line[2:]
		case c == '#':
			_, rest, _ := strings.Cut(line, "\n")
			line = "\n" + rest
			if rest == "" {
				line = ""
			}
		case strings.HasPrefix(line, "||"), strings.HasPrefix(line, "&&"):
			line = line[2:]
			finish(false)
		case c == '|':
			line = strings.TrimPrefix(line[1:], "&")
			finish(true)
		case strings.HasPrefix(line, "<<") && !strings.HasPrefix(line, "<<<"):
			line = skipDocument(line)
			piped = true
		case c == '<' || c == '>' || strings.HasPrefix(line, "&>") || redirects(line):
			rest := strings.TrimLeft(line, "0123456789&<>|")
			piped = piped || strings.Contains(line[:len(line)-len(rest)], "<")
			_, line = now.nextWord(strings.TrimLeft(rest, " \t"))
		case c == ';' || c == '\n':
			line = line[1:]
			finish(false)
			list = now
		case c == '&':
			line = line[1:]
			finish(false)
			now = list // The list runs in a shell of its own.
		case c == '(':
			line = line[1:]
			finish(false)
			parents = append(parents, subshell{now, list})
			list = now
		case c == ')':
			line = line[1:]
			finish(false)
			if last := len(parents) - 1; last >= 0 {
				now, list = parents[last].parent, parents[last].list
				parents = parents[:last]
			}
		default:
			var next word
			next, line = now.nextWord(line)
			words = append(words, next)
		}
	}
	finish(false)
	return commands
}

// redirects reports whether a line begins with a redirection such as 2>&1.
func redirects(line string) bool {
	rest := strings.TrimLeft(line, "0123456789")
	return len(rest) != len(line) && rest != "" && (rest[0] == '<' || rest[0] == '>')
}

// withoutKeyword removes the parts of a compound command before a simple one.
func withoutKeyword(words []word) []word {
	keywords := []string{"do", "then", "else", "elif", "if", "while", "until", "!", "{", "}", "time", "command", "exec"}
	for len(words) != 0 && slices.Contains(keywords, words[0].text) {
		words = words[1:]
	}
	return words
}

// withoutPrefix removes what can come before the name of a command.
func withoutPrefix(words []word) []word {
	for len(words) != 0 && assigned(words[0].text) != "" {
		words = withoutKeyword(words[1:])
	}
	return words
}

func (s shell) changeDirectory(arguments []word) string {
	if len(arguments) != 1 || arguments[0].open || strings.HasPrefix(arguments[0].text, "~") || arguments[0].text == "-" {
		return ""
	}
	return resolve(s.dir, arguments[0].text)
}

// resolve returns an absolute path, or "" if the directory is not known.
func resolve(dir, path string) string {
	switch {
	case filepath.IsAbs(path):
		return filepath.Clean(path)
	case dir == "":
		return ""
	default:
		return filepath.Join(dir, path)
	}
}

// skipDocument removes a here-document. The rest of its first line stays.
func skipDocument(line string) string {
	line, indented := strings.CutPrefix(line[2:], "-")
	end, line := shell{}.nextWord(strings.TrimLeft(line, " \t"))
	first, body, found := strings.Cut(line, "\n")
	if !found {
		return line
	}
	for body != "" {
		var text string
		text, body, _ = strings.Cut(body, "\n")
		if indented {
			text = strings.TrimLeft(text, "\t")
		}
		if text == end.text {
			break
		}
	}
	return first + "\n" + body
}

// nextWord cuts the first word from a line that begins with one.
func (s shell) nextWord(line string) (word, string) {
	var text strings.Builder
	open := false
	i := 0
	if home, ok := s.value("HOME"); ok && (line == "~" || strings.HasPrefix(line, "~/")) {
		text.WriteString(home)
		i++
	}
	for i < len(line) {
		switch c := line[i]; c {
		case ' ', '\t', '\r', '\n', ';', '&', '|', '<', '>', '(', ')':
			if c == '(' && assigned(text.String()) != "" {
				open = true // A list has more than one value.
			}
			return word{text.String(), open}, line[i:]
		case '\\':
			if i++; i < len(line) {
				text.WriteByte(line[i])
			}
			i++
		case '\'':
			quoted, _, _ := strings.Cut(line[i+1:], "'")
			text.WriteString(quoted)
			i += len(quoted) + 2
		case '"':
			quoted, length, unknown := s.doubleQuoted(line[i+1:])
			text.WriteString(quoted)
			open = open || unknown
			i += length + 1
		case '$', '`':
			value, length, known := s.expand(line[i:])
			text.WriteString(value)
			// Without quotes, the shell can split a value or look for files.
			open = open || !known || strings.ContainsAny(value, " \t\n*?[")
			i += length
		default:
			text.WriteByte(c)
			i++
		}
	}
	return word{text.String(), open}, ""
}

// doubleQuoted reads up to the closing quote and returns the length with it.
func (s shell) doubleQuoted(line string) (text string, length int, open bool) {
	var b strings.Builder
	for i := 0; i < len(line); {
		switch c := line[i]; {
		case c == '"':
			return b.String(), i + 1, open
		case c == '\\' && i+1 < len(line) && strings.IndexByte("$`\"\\\n", line[i+1]) >= 0:
			b.WriteByte(line[i+1])
			i += 2
		case c == '`' || c == '$' && i+1 < len(line) && line[i+1] != '"' && line[i+1] != '|' && line[i+1] != ')' && line[i+1] != ' ':
			value, n, known := s.expand(line[i:])
			b.WriteString(value)
			open = open || !known
			i += n
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String(), len(line), open
}

// substitution returns the length of a variable or command substitution at the
// start of a text.
func substitution(line string) int {
	if line[0] == '`' {
		if end := strings.IndexByte(line[1:], '`'); end >= 0 {
			return end + 2
		}
		return len(line)
	}
	closing := map[byte]byte{'(': ')', '{': '}'}
	if len(line) == 1 || closing[line[1]] == 0 {
		return 1
	}
	depth := 0
	for i := 1; i < len(line); i++ {
		switch line[i] {
		case line[1]:
			depth++
		case closing[line[1]]:
			if depth--; depth == 0 {
				return i + 1
			}
		}
	}
	return len(line)
}
