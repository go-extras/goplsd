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

// block is a part of a line between two words or signs, such as if and fi.
type block struct {
	opening string // its first word, or "(" for a subshell
	// changed names what its commands set. They perhaps did not run.
	changed []string
	outside shell // the state before a subshell
	list    list  // the one that the block belongs to
}

// list is a sequence such as a && b || c.
type list struct {
	before  shell
	failing bool     // An earlier command can have ended it.
	either  bool     // It has ||, so each later command runs only sometimes.
	changed []string // by commands that perhaps did not run
}

// lineParser reads a line. now has the state for the next command.
type lineParser struct {
	now      shell
	list     list
	blocks   []block
	words    []word
	piped    bool // The command reads the output of another one.
	input    bool // It reads a file or a text of the line.
	commands []command
}

// parseShell finds the simple commands of a line. It knows the parts of the
// shell language that agents use for look-ups, and is no complete parser: a
// construct that it does not know only costs a reminder.
func parseShell(line string, now shell) []command {
	p := lineParser{now: now, list: list{before: now}}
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
			p.finish(false)
			if c == '|' {
				p.now, p.list.either = p.now.forget(p.list.changed), true
			}
			line = line[2:]
		case c == '|':
			line = strings.TrimPrefix(line[1:], "&")
			p.finish(true)
		case strings.HasPrefix(line, "<<") && !strings.HasPrefix(line, "<<<"):
			line = skipDocument(line)
			p.input = true
		case c == '<' || c == '>' || strings.HasPrefix(line, "&>") || redirects(line):
			rest := strings.TrimLeft(line, "0123456789&<>|")
			p.input = p.input || strings.Contains(line[:len(line)-len(rest)], "<")
			_, line = p.now.nextWord(strings.TrimLeft(rest, " \t"))
		case c == ';' || c == '\n':
			p.finish(false)
			p.endList()
			if last := len(p.blocks) - 1; last >= 0 && strings.HasPrefix(line, ";;") {
				p.now = p.now.forget(p.blocks[last].changed) // The next case begins.
			}
			line = line[1:]
		case c == '&':
			line = line[1:]
			p.finish(false)
			p.now, p.list.changed = p.list.before, nil // The list runs in a shell of its own.
			p.endList()
		case c == '(':
			line = line[1:]
			p.finish(false)
			p.open("(")
		case c == ')':
			line = line[1:]
			p.finish(false)
			if last := len(p.blocks) - 1; last >= 0 && p.blocks[last].opening == "(" {
				p.close()
			}
		default:
			state := p.now
			if len(p.words) != 0 && isAssignment(line) && len(withoutPrefix(p.words)) == 0 {
				state = p.now.run(p.words) // B=$A in A=1 B=$A has the new value.
			}
			var next word
			next, line = state.nextWord(line)
			if p.words = append(p.words, next); len(p.words) == 1 {
				p.enterBlock()
			}
		}
	}
	p.finish(false)
	return p.commands
}

// finish ends a simple command. With pipe, another one reads its output.
func (p *lineParser) finish(pipe bool) {
	before := p.now
	alone := !p.piped && !pipe // Each part of a pipe runs in a shell of its own.
	if len(p.words) != 0 && alone {
		p.now = p.now.run(p.words)
	}
	words := withoutPrefix(p.words)
	changes := len(words) == 0 // only assignments
	if len(words) != 0 {
		var dir string
		if dir, changes = p.now.changeDirectory(words); !changes {
			p.commands = append(p.commands, command{words: words, dir: p.now.dir, input: p.piped || p.input})
		} else if alone {
			p.now.dir = dir
		}
	}
	changed := p.now.differences(before)
	if p.list.either {
		p.now = p.now.forget(changed)
	} else if p.list.failing {
		p.list.changed = append(p.list.changed, changed...)
	}
	if last := len(p.blocks) - 1; last >= 0 {
		p.blocks[last].changed = append(p.blocks[last].changed, changed...)
	}
	if !changes || !alone {
		p.list.failing = p.list.failing || !alone || !succeeds(words)
	}
	p.words, p.piped, p.input = nil, pipe, false
}

// endList forgets what the commands set that perhaps did not run.
func (p *lineParser) endList() {
	p.now = p.now.forget(p.list.changed)
	p.list = list{before: p.now}
}

func (p *lineParser) open(opening string) {
	p.blocks = append(p.blocks, block{opening: opening, outside: p.now, list: p.list})
	p.list = list{before: p.now}
}

func (p *lineParser) close() {
	last := len(p.blocks) - 1
	if last < 0 {
		return
	}
	p.endList()
	ended := p.blocks[last]
	p.blocks = p.blocks[:last]
	if ended.opening == "(" {
		p.now = ended.outside
	} else {
		p.now = p.now.forget(ended.changed)
		if last > 0 {
			p.blocks[last-1].changed = append(p.blocks[last-1].changed, ended.changed...)
		}
	}
	p.list = ended.list
	p.list.failing = true
}

// enterBlock removes the first word if it belongs to a compound command and
// not to a simple one.
func (p *lineParser) enterBlock() {
	last := len(p.blocks) - 1
	switch first := p.words[0].text; first {
	case "if", "while", "until", "{":
		p.open(first)
	case "for", "select", "case":
		p.open(first)
		return // The next words are not a command.
	case "else", "elif":
		if last >= 0 {
			p.now = p.now.forget(p.blocks[last].changed)
		}
	case "fi", "done", "esac", "}":
		if last >= 0 && p.blocks[last].opening != "(" {
			p.close()
		}
	default:
		if !isKeyword(p.words[0]) {
			return
		}
	}
	p.words = nil
}

// succeeds reports whether a command always succeeds, as far as it matters for
// the commands after &&.
func succeeds(words []word) bool {
	return slices.Contains([]string{"echo", "printf", "true", ":", "set", "export", "declare", "typeset", "readonly", "local", "unset"}, words[0].text)
}

// redirects reports whether a line begins with a redirection such as 2>&1.
func redirects(line string) bool {
	rest := strings.TrimLeft(line, "0123456789")
	return len(rest) != len(line) && rest != "" && (rest[0] == '<' || rest[0] == '>')
}

func isKeyword(w word) bool {
	return slices.Contains([]string{"do", "then", "else", "elif", "if", "while", "until", "!", "{", "}", "time", "command", "exec"}, w.text)
}

// withoutKeyword removes the parts of a compound command before a simple one.
func withoutKeyword(words []word) []word {
	for len(words) != 0 && isKeyword(words[0]) {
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

// changeDirectory returns the new directory after a command such as cd, or ""
// if it is not known. It reports whether the command is one.
func (s shell) changeDirectory(words []word) (string, bool) {
	switch words[0].text {
	case "cd", "pushd":
	case "popd":
		return "", true
	default:
		return "", false
	}
	if len(words) != 2 || words[1].open || strings.HasPrefix(words[1].text, "~") || words[1].text == "-" {
		return "", true
	}
	return resolve(s.dir, words[1].text), true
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
		case '~':
			// The home directory is at the start of a word or of a value.
			value := assigned(text.String()) != "" && (line[i-1] == '=' || line[i-1] == ':')
			home, ok := s.value("HOME")
			if ok = ok && (i+1 == len(line) || strings.IndexByte("/ \t\r\n;&|<>()", line[i+1]) >= 0); ok && (i == 0 || value) {
				text.WriteString(home)
			} else {
				text.WriteByte(c)
				open = open || value
			}
			i++
		default:
			text.WriteByte(c)
			i++
		}
	}
	return word{text.String(), open}, ""
}

// isAssignment reports whether a line begins with a word such as name=value.
func isAssignment(line string) bool {
	name, _, ok := strings.Cut(line, "=")
	return ok && isIdentifier(strings.TrimSuffix(name, "+"))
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
