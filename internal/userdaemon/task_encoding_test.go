package userdaemon

import (
	"encoding/xml"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestTaskDefinitionUnicodeEncoding(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	// Exercise both one-unit characters and a surrogate pair, including the
	// byte-order mark needed by the native task XML file reader.
	c.Assert(encodeTaskDefinition("Až\U00010400"), qt.DeepEquals, []byte{0xff, 0xfe, 0x41, 0, 0x7e, 0x01, 0x01, 0xd8, 0, 0xdc})
	definition := encodeTaskDefinition(`<?xml version="1.0" encoding="UTF-16"?><Task><Command>C:\space ž\𐐀.exe</Command></Task>`)
	var document struct {
		Command string `xml:"Command"`
	}
	c.Assert(xml.Unmarshal(decodeTaskOutput(definition), &document), qt.IsNil)
	c.Assert(document.Command, qt.Equals, `C:\space ž\𐐀.exe`)
}

func TestTaskOutputWithUTF8BytesAndUTF16Declaration(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	var document struct{ Command string }
	transcoded := []byte(`<?xml version="1.0" encoding="UTF-16"?><Task><Command>C:\tools ž\goplsd.exe</Command></Task>`)
	c.Assert(xml.Unmarshal(decodeTaskOutput(transcoded), &document), qt.IsNil)
	c.Assert(document.Command, qt.Equals, `C:\tools ž\goplsd.exe`)
}
