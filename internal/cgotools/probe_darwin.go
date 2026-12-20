package cgotools

import (
	"bytes"
	"regexp"
)

const maxProbeLine = 16 << 10

// Test-only. Count benign symbol labels separately.
type labelProbe struct {
	tail                      []byte
	symbols, other, oversized int
	reason                    string
}

var labelPattern = regexp.MustCompile("^asm(__)?[ \\t]*\\([ \\t]*(\"[a-zA-Z0-9_$]+\"[ \\t]*)+\\)")

func (l *labelProbe) examine(line []byte) {
	for {
		start := bytes.Index(line, []byte("asm"))
		if start < 0 {
			return
		}
		p := line[start:]
		if match := labelPattern.Find(p); match != nil {
			l.symbols++
		} else {
			l.other++
			if diagFile524 != nil {
				kind := p[:min(116, len(p))]
				if !bytes.ContainsAny(kind, "/\\") && bytes.Count(kind, []byte(`"`)) >= 2 {
					log524("asm-shape", string(kind[:bytes.LastIndexByte(kind, '"')+1]))
				} else {
					log524("asm-shape", string(kind[:min(31, bytes.IndexByte(append(bytes.Clone(kind), '"'), '"')+1)]))
				}
			}
			if l.reason == "" {
				switch {
				case bytes.Contains(p[:min(24, len(p))], []byte("volatile")):
					l.reason = "volatile"
				case bytes.HasPrefix(p, []byte("asm(")) || bytes.HasPrefix(p, []byte("asm__(")):
					l.reason = "expression"
				case bytes.HasPrefix(p, []byte("asm ")):
					l.reason = "space"
				case bytes.HasPrefix(p, []byte("asm_")):
					l.reason = "underscore"
				default:
					l.reason = "other"
				}
			}
		}
		line = p[3:]
	}
}
func (l *labelProbe) Write(b []byte) (int, error) {
	n := len(b)
	for len(b) > 0 {
		head, rest, found := bytes.Cut(b, []byte("\n"))
		if len(l.tail)+len(head) > maxProbeLine {
			l.oversized++
			l.tail = nil
		} else {
			l.tail = append(l.tail, head...)
		}
		if found {
			l.examine(l.tail)
			l.tail = l.tail[:0]
		}
		b = rest
	}
	return n, nil
}
