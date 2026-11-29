package editor

import (
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestMapLSPURIsPreservesOpaquePayloadsAndIDs(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	short := "file:///C:/RUNNER~1/api.go"
	long := "file:///C:/runneradmin/api.go"
	raw := []byte(`{"id":9007199254740993,"params":{"textDocument":{"uri":"` + short + `","text":"` + short + `"},"data":{"uri":"` + short + `"},"changes":[{"uri":"` + short + `"}]}}`)
	rewrite := func(uri string) string { return strings.Replace(uri, short, long, 1) }
	mapped, err := mapLSPURIs(raw, rewrite)
	c.Assert(err, qt.IsNil)
	c.Assert(string(mapped), qt.Contains, `"id":9007199254740993`)
	c.Assert(string(mapped), qt.Contains, `"text":"`+short+`"`)
	c.Assert(string(mapped), qt.Contains, `"data":{"uri":"`+short+`"}`)
	c.Assert(strings.Count(string(mapped), long), qt.Equals, 2)
	raw = []byte(`{"result":{"changes":{"` + short + `":[]}}}`)
	mapped, err = mapLSPURIs(raw, rewrite)
	c.Assert(err, qt.IsNil)
	c.Assert(string(mapped), qt.Contains, `"changes":{"`+long+`":[]}`)
}
