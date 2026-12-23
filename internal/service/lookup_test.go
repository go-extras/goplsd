package service

import (
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
)

func TestLookupReachesItsConnectionOnly(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	s := &Service{}
	first, second := strings.Repeat("a", 26), strings.Repeat("b", 26)
	answers, err := s.openLookup(first)
	c.Assert(err, qt.IsNil)
	others, err := s.openLookup(second)
	c.Assert(err, qt.IsNil)
	_, err = s.openLookup(first)
	c.Assert(failureData(err).Code, qt.Equals, contract.CodeConflict)

	reply := func(request Request) contract.Code {
		request.Version, request.Operation = ProtocolVersion, "mcp.select"
		if response := s.Control(t.Context(), request); response.Error != nil {
			return response.Error.Code
		}
		return ""
	}
	selection := bridge.Selection{Root: "/a", Profile: "p"}
	c.Assert(reply(Request{Lookup: first, Selection: selection, Preparing: true}), qt.Equals, contract.Code(""))
	c.Assert(reply(Request{Lookup: first, Selection: selection}), qt.Equals, contract.Code(""))
	// A launcher has no third answer.
	c.Assert(reply(Request{Lookup: first, Selection: selection}), qt.Equals, contract.CodeOverloaded)
	c.Assert(<-answers, qt.Equals, bridge.Lookup{Root: "/a", Profile: "p", Preparing: true})
	c.Assert(<-answers, qt.Equals, bridge.Lookup{Root: "/a", Profile: "p"})
	c.Assert(others, qt.HasLen, 0)

	s.closeLookup(first)
	c.Assert(reply(Request{Lookup: first, Selection: selection}), qt.Equals, contract.CodeUnknownContext)
	c.Assert(reply(Request{Selection: selection}), qt.Equals, contract.CodeUnknownContext)
}

func TestLookupNameIsBounded(t *testing.T) {
	t.Parallel()
	for _, row := range []struct{ name, lookup string }{
		{name: "short", lookup: "a"},
		{name: "long", lookup: strings.Repeat("a", 65)},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			_, err := (&Service{}).openLookup(row.lookup)
			c.Assert(failureData(err).Code, qt.Equals, contract.CodeInvalidConfiguration)
		})
	}
}
