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

func TestTaskQueryEncodingDeclaration(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		data   string
		want   string
		reject bool
	}{
		{
			name: "UTF-8 query with UTF-16 declaration",
			data: `<?xml version="1.0" encoding="UTF-16"?><Task><Command>C:\space ž\𐐀.exe</Command><Note encoding="UTF-16"/></Task>`,
			want: `<?xml version="1.0" encoding="UTF-8"?><Task><Command>C:\space ž\𐐀.exe</Command><Note encoding="UTF-16"/></Task>`,
		},
		{
			name:   "invalid UTF-8 remains rejected",
			data:   "<?xml version=\"1.0\" encoding=\"UTF-16\"?><Task>\xff</Task>",
			want:   "<?xml version=\"1.0\" encoding=\"UTF-16\"?><Task>\xff</Task>",
			reject: true,
		},
		{
			name:   "unsupported encoding remains rejected",
			data:   `<?xml version="1.0" encoding="windows-1252"?><Task/>`,
			want:   `<?xml version="1.0" encoding="windows-1252"?><Task/>`,
			reject: true,
		},
		{
			name: "content is never normalized",
			data: `<Task><Note encoding="UTF-16"/></Task>`,
			want: `<Task><Note encoding="UTF-16"/></Task>`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			decoded := decodeTaskOutput([]byte(test.data))
			c.Assert(string(decoded), qt.Equals, test.want)
			var document any
			err := xml.Unmarshal(decoded, &document)
			if test.reject {
				c.Assert(err, qt.IsNotNil)
			} else {
				c.Assert(err, qt.IsNil)
			}
		})
	}
}
