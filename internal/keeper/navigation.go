package keeper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"unicode/utf8"
)

type Position struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

type Range struct {
	Start Position `json:"start"`
	End   Position `json:"end"`
}

type Location struct {
	URI   string `json:"uri"`
	Range Range  `json:"range"`
}

type Navigation struct {
	URI                string
	Position           Position
	References         bool
	IncludeDeclaration bool
}

// UTF16Position uses the keeper's LSP default position encoding. Its callers
// supply bytes from the verified saved file, not from an editor overlay.
func UTF16Position(source []byte, offset int) (Position, error) {
	if offset < 0 || offset > len(source) || offset < len(source) && !utf8.RuneStart(source[offset]) {
		return Position{}, errors.New("offset is outside a UTF-8 character boundary")
	}
	prefix := source[:offset]
	position := Position{Line: bytes.Count(prefix, []byte{'\n'})}
	line := prefix[bytes.LastIndexByte(prefix, '\n')+1:]
	if offset < len(source) && len(line) > 0 && line[len(line)-1] == '\r' && source[offset] == '\n' {
		return Position{}, errors.New("offset is inside a CRLF line ending")
	}
	for len(line) > 0 {
		value, width := utf8.DecodeRune(line)
		if value == utf8.RuneError && width == 1 {
			return Position{}, errors.New("source line is not valid UTF-8")
		}
		position.Character++
		if value > 0xffff {
			position.Character++
		}
		line = line[width:]
	}
	return position, nil
}

// Navigate invokes only the two supported LSP navigation methods on the
// initialized saved-file keeper. The caller owns scope and freshness checks.
func (k *Client) Navigate(ctx context.Context, query Navigation) ([]Location, error) {
	params := map[string]any{"textDocument": map[string]string{"uri": query.URI}, "position": query.Position}
	method := "textDocument/definition"
	if query.References {
		method = "textDocument/references"
		params["context"] = map[string]bool{"includeDeclaration": query.IncludeDeclaration}
	}
	var response json.RawMessage
	if err := k.Call(ctx, method, params, &response); err != nil {
		return nil, err
	}
	return navigationLocations(response, query.References)
}

func navigationLocations(response json.RawMessage, references bool) ([]Location, error) {
	response = bytes.TrimSpace(response)
	result := []Location{}
	if bytes.Equal(response, []byte("null")) {
		return result, nil
	}
	var items []json.RawMessage
	if !references && len(response) != 0 && response[0] == '{' {
		items = []json.RawMessage{response}
	} else if err := json.Unmarshal(response, &items); err != nil {
		return nil, err
	}
	for _, item := range items {
		type wireRange struct {
			Start *Position `json:"start"`
			End   *Position `json:"end"`
		}
		var wire struct {
			URI            string     `json:"uri"`
			Range          *wireRange `json:"range"`
			TargetURI      string     `json:"targetUri"`
			SelectionRange *wireRange `json:"targetSelectionRange"`
		}
		if err := json.Unmarshal(item, &wire); err != nil {
			return nil, err
		}
		uri, span := wire.URI, wire.Range
		if !references && uri == "" {
			uri, span = wire.TargetURI, wire.SelectionRange
		}
		if uri == "" || span == nil || !validPosition(span.Start) || !validPosition(span.End) || span.Start.Line > span.End.Line ||
			span.Start.Line == span.End.Line && span.Start.Character > span.End.Character {
			return nil, errors.New("invalid LSP navigation location")
		}
		result = append(result, Location{URI: uri, Range: Range{Start: *span.Start, End: *span.End}})
	}
	return result, nil
}

func validPosition(p *Position) bool {
	return p != nil && p.Line >= 0 && p.Line <= math.MaxInt32 && p.Character >= 0 && p.Character <= math.MaxInt32
}
