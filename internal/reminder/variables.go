package reminder

import (
	"maps"
	"slices"
	"strings"
)

// shell is the state that commands of a shell line change.
type shell struct {
	dir string // the working directory, or "" if it is not known
	// variables that the line sets. One with an open word has an unknown value
	// and hides the variable of the environment.
	variables   map[string]word
	environment func(string) (string, bool)
}

// set returns the state with another value of a variable. Subshells have
// copies of the state, so it never changes the map.
func (s shell) set(name string, value word) shell {
	s.variables = maps.Clone(s.variables)
	if s.variables == nil {
		s.variables = make(map[string]word)
	}
	s.variables[name] = value
	return s
}

// workingDirectory stands for the directory in a list of changed variables.
const workingDirectory = "PWD"

// forget returns the state with unknown values.
func (s shell) forget(names []string) shell {
	for _, name := range names {
		if name == workingDirectory {
			s.dir = ""
		} else {
			s = s.set(name, word{open: true})
		}
	}
	return s
}

// differences names what has another value than in an earlier state.
func (s shell) differences(before shell) []string {
	var names []string
	for name, value := range s.variables {
		if old, ok := before.variables[name]; !ok || old != value {
			names = append(names, name)
		}
	}
	if s.dir != before.dir {
		names = append(names, workingDirectory)
	}
	return names
}

func (s shell) value(name string) (string, bool) {
	switch name {
	case workingDirectory:
		return s.dir, s.dir != ""
	case "OLDPWD":
		return "", false
	}
	if set, ok := s.variables[name]; ok {
		return set.text, !set.open
	}
	if s.environment == nil {
		return "", false
	}
	return s.environment(name)
}

// run applies a command that only changes the state, such as an assignment.
func (s shell) run(words []word) shell {
	switch words[0].text {
	case "for", "read", "unset", "getopts", "select", "mapfile":
		for _, name := range words[1:] {
			s = s.set(name.text, word{open: true})
		}
		return s
	case "export", "local", "declare", "typeset", "readonly":
		return s.declare(words[0].text, words[1:])
	case "eval", "source", ".":
		s.variables, s.environment = nil, nil // It can change all of them.
		if words[0].text == "eval" {
			s.dir = ""
		}
		return s
	}
	if slices.ContainsFunc(words, func(w word) bool { return assigned(w.text) == "" }) {
		return s // The assignments are only for the command after them.
	}
	for _, w := range words {
		s = s.assign(w, true)
	}
	return s
}

// declare applies a command such as export or declare with its arguments.
func (s shell) declare(builtin string, arguments []word) shell {
	plain := true // No option changes the value or its meaning.
	for _, w := range arguments {
		switch {
		case strings.HasPrefix(w.text, "-") || strings.HasPrefix(w.text, "+"):
			plain = plain && strings.Trim(w.text[1:], "grx") == ""
		case assigned(w.text) != "":
			s = s.assign(w, plain)
		case isIdentifier(w.text) && (!plain || builtin != "export" && builtin != "readonly"):
			s = s.set(w.text, word{open: true}) // In a function, it is a new variable.
		}
	}
	return s
}

// assign applies one word such as name=value.
func (s shell) assign(w word, known bool) shell {
	name := assigned(w.text)
	value := word{text: w.text[len(name)+1:], open: w.open || !known}
	if added, ok := strings.CutSuffix(name, "+"); ok {
		name, value.open = added, true
	}
	return s.set(name, value)
}

// assigned returns the name in a word such as name=value, or in name+=value
// the name with the plus sign.
func assigned(text string) string {
	name, _, ok := strings.Cut(text, "=")
	if !ok || !isIdentifier(strings.TrimSuffix(name, "+")) {
		return ""
	}
	return name
}

// expand replaces the variable at the start of a text. It returns the length
// of the expression, and whether the value is known.
func (s shell) expand(line string) (text string, length int, known bool) {
	name := ""
	trim := ""
	if strings.HasPrefix(line, "${") {
		length = substitution(line)
		name = strings.TrimSuffix(line[2:length], "}")
		if directory, ok := strings.CutSuffix(name, "%/"); ok {
			name, trim = directory, "/"
		}
	} else if line[0] == '$' {
		end := 1
		for end < len(line) && (line[end] == '_' || line[end] >= '0' && line[end] <= '9' || line[end]|0x20 >= 'a' && line[end]|0x20 <= 'z') {
			end++
		}
		if end > 1 && end+1 < len(line) && line[end] == ':' && line[end+1]|0x20 >= 'a' && line[end+1]|0x20 <= 'z' {
			end = 1 // In zsh, this can change the value.
		}
		name, length = line[1:end], end
	}
	if isIdentifier(name) {
		if value, ok := s.value(name); ok {
			return strings.TrimSuffix(value, trim), length, true
		}
	}
	length = max(length, substitution(line))
	return line[:length], length, false
}
