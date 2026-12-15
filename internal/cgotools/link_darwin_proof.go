package cgotools

import (
	"bytes"
	"errors"
	"unicode/utf8"
)

func parseLinkInfo(dir, workDir string, data []byte) (map[string]bool, error) {
	// See depLinkerVersion and the dependency opcodes in Apple ld64's Options.h.
	const version, input, missing, output = 0x00, 0x10, 0x11, 0x40
	if len(data) == 0 || data[0] != version {
		return nil, errors.New("missing cgo linker dependency version")
	}
	identity, data, ok := bytes.Cut(data[1:], []byte{0})
	if !ok || len(identity) == 0 || !utf8.Valid(identity) {
		return nil, errors.New("invalid cgo linker dependency version")
	}
	var inputSeen, outputSeen bool
	files := make(map[string]bool)
	for len(data) > 0 {
		op := data[0]
		value, rest, ok := bytes.Cut(data[1:], []byte{0})
		if !ok || len(value) == 0 || !utf8.Valid(value) {
			return nil, errors.New("invalid cgo linker dependency record")
		}
		data = rest
		switch op {
		case output:
			outputSeen = true
			continue
		case input, missing:
			inputSeen = inputSeen || op == input
			path := linkPath(dir, string(value))
			if privateLinkInput(workDir, path) {
				continue
			}
			if previous, recorded := files[path]; recorded && previous != (op == input) {
				return nil, errors.New("conflicting cgo linker dependency records")
			}
			files[path] = op == input
		default:
			return nil, errors.New("unknown cgo linker dependency record")
		}
	}
	if !outputSeen || !inputSeen {
		return nil, errors.New("incomplete cgo linker dependency records")
	}
	return files, nil
}
