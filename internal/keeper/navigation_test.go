package keeper

import (
	"bufio"
	"encoding/json"
	"testing"
)

func TestNavigateSendsUTF16PositionAndReferencesContext(t *testing.T) {
	t.Parallel()
	const source = "package example\r\n/* 🌕 */ Mark()\n"
	const offset = len("package example\r\n/* 🌕 */ ")
	position, err := UTF16Position([]byte(source), offset)
	if err != nil || position != (Position{Line: 1, Character: 9}) {
		t.Fatalf("byte offset to UTF-16 position = %+v, %v", position, err)
	}
	for _, invalid := range []int{len("package example\r"), len("package example\r\n/* ") + 1, len(source) + 1} {
		if _, err := UTF16Position([]byte(source), invalid); err == nil {
			t.Errorf("unexpectedly accepted invalid byte offset %d", invalid)
		}
	}
	client, peer := fixtureClient(t, nil)
	const uri = "file:///workspace/example.go"
	requests := make(chan message, 1)
	server := make(chan error, 1)
	go func() {
		request, err := readMessage(peer, bufio.NewReader(peer))
		requests <- request
		if err != nil {
			server <- err
			return
		}
		server <- sendMessage(peer, map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": []Location{{URI: uri, Range: Range{Start: position, End: Position{Line: 1, Character: 13}}}}})
	}()
	locations, err := client.Navigate(t.Context(), Navigation{URI: uri, Position: position, References: true})
	if err != nil || len(locations) != 1 || locations[0].Range.Start != position {
		t.Fatalf("navigation result = %+v, %v", locations, err)
	}
	if err := <-server; err != nil {
		t.Fatal(err)
	}
	var params struct {
		TextDocument struct{ URI string }
		Position     Position
		Context      map[string]bool
	}
	request := <-requests
	err = json.Unmarshal(request.Params, &params)
	include, present := params.Context["includeDeclaration"]
	if err != nil || request.Method != "textDocument/references" || params.TextDocument.URI != uri || params.Position != position || !present || include {
		t.Fatalf("navigation request = %s %s, error %v", request.Method, request.Params, err)
	}
}

func TestNavigationAcceptsDefinitionSelectionRange(t *testing.T) {
	t.Parallel()
	const link = `[{"targetUri":"file:///workspace/example.go","targetRange":{"start":{"line":3,"character":0},"end":{"line":5,"character":0}},"targetSelectionRange":{"start":{"line":3,"character":5},"end":{"line":3,"character":9}}}]`
	locations, err := navigationLocations(json.RawMessage(link), false)
	if err != nil || len(locations) != 1 || locations[0].Range != (Range{Start: Position{3, 5}, End: Position{3, 9}}) {
		t.Fatalf("definition selection = %+v, %v", locations, err)
	}
	if _, err := navigationLocations(json.RawMessage(link), true); err == nil {
		t.Error("accepted a location link in a references response")
	}
}
