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
func parseShell(line, dir string) []command {
	var commands []command
	var words []word
	piped := false
	list := dir // the directory before a list of commands such as a && b
	type shell struct{ dir, list string }
	var parents []shell
	finish := func(pipe bool) {
		words = withoutPrefix(words)
		if len(words) != 0 {
			if words[0].text == "cd" && !piped && !pipe {
				dir = changeDirectory(dir, words[1:])
			} else {
				commands = append(commands, command{words: words, dir: dir, input: piped})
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
			_, line = nextWord(strings.TrimLeft(rest, " \t"))
		case c == ';' || c == '\n':
			line = line[1:]
			finish(false)
			list = dir
		case c == '&':
			line = line[1:]
			finish(false)
			dir = list // The list runs in a shell of its own.
		case c == '(':
			line = line[1:]
			finish(false)
			parents = append(parents, shell{dir, list})
			list = dir
		case c == ')':
			line = line[1:]
			finish(false)
			if last := len(parents) - 1; last >= 0 {
				dir, list = parents[last].dir, parents[last].list
				parents = parents[:last]
			}
		default:
			var next word
			next, line = nextWord(line)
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

// withoutPrefix removes what can come before the name of a command.
func withoutPrefix(words []word) []word {
	keywords := []string{"do", "then", "else", "elif", "if", "while", "until", "!", "{", "}", "time", "command", "exec"}
	for len(words) != 0 {
		name, _, assigns := strings.Cut(words[0].text, "=")
		if slices.Contains(keywords, words[0].text) || assigns && isIdentifier(name) {
			words = words[1:]
			continue
		}
		break
	}
	return words
}

func changeDirectory(dir string, arguments []word) string {
	if len(arguments) != 1 || arguments[0].open || strings.HasPrefix(arguments[0].text, "~") || arguments[0].text == "-" {
		return ""
	}
	return resolve(dir, arguments[0].text)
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
	end, line := nextWord(strings.TrimLeft(line, " \t"))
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
func nextWord(line string) (word, string) {
	var text strings.Builder
	open := false
	i := 0
	for i < len(line) {
		switch c := line[i]; c {
		case ' ', '\t', '\r', '\n', ';', '&', '|', '<', '>', '(', ')':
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
			quoted, length, replaced := doubleQuoted(line[i+1:])
			text.WriteString(quoted)
			open = open || replaced
			i += length + 1
		case '$', '`':
			length := substitution(line[i:])
			text.WriteString(line[i : i+length])
			open = true
			i += length
		default:
			text.WriteByte(c)
			i++
		}
	}
	return word{text.String(), open}, ""
}

// doubleQuoted reads up to the closing quote and returns the length with it.
func doubleQuoted(line string) (text string, length int, open bool) {
	var b strings.Builder
	for i := 0; i < len(line); {
		switch c := line[i]; {
		case c == '"':
			return b.String(), i + 1, open
		case c == '\\' && i+1 < len(line) && strings.IndexByte("$`\"\\\n", line[i+1]) >= 0:
			b.WriteByte(line[i+1])
			i += 2
		case c == '`' || c == '$' && i+1 < len(line) && line[i+1] != '"' && line[i+1] != '|' && line[i+1] != ')' && line[i+1] != ' ':
			n := substitution(line[i:])
			b.WriteString(line[i : i+n])
			open = true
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
