package gitindex

import (
	"bytes"
	"crypto/sha1" // #nosec G505 -- test fixture for Git's specified SHA-1 index format.
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type testEntry struct {
	path  string
	flags uint16
	mode  uint32
	size  uint32
	mtime uint32
	oid   byte
}

func writeTestIndex(t *testing.T, entries []testEntry, extension string) string {
	t.Helper()
	var data bytes.Buffer
	writeBinary := func(value any) {
		if err := binary.Write(&data, binary.BigEndian, value); err != nil {
			t.Fatal(err)
		}
	}
	data.WriteString("DIRC")
	writeBinary(uint32(2))
	writeBinary(uint32(len(entries))) // #nosec G115 -- bounded test fixture.
	for _, entry := range entries {
		start := data.Len()
		fields := []uint32{0, 0, entry.mtime, 17, 1, 2, entry.mode, 3, 4, entry.size}
		for _, field := range fields {
			writeBinary(field)
		}
		data.Write(bytes.Repeat([]byte{entry.oid}, sha1Bytes))
		flags := entry.flags | uint16(min(len(entry.path), 0x0fff)) // #nosec G115 -- path length is bounded by the fixture.
		writeBinary(flags)
		data.WriteString(entry.path)
		data.WriteByte(0)
		for (data.Len()-start)%8 != 0 {
			data.WriteByte(0)
		}
	}
	if extension != "" {
		data.WriteString(extension)
		writeBinary(uint32(0))
	}
	checksum := sha1.Sum(data.Bytes()) // #nosec G401 -- test fixture for Git's specified checksum.
	data.Write(checksum[:])
	path := filepath.Join(t.TempDir(), "index")
	if err := os.WriteFile(path, data.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadSHA1OrdinaryVersionTwoIndex(t *testing.T) {
	path := writeTestIndex(t, []testEntry{
		{path: "a.go", mode: 0o100644, size: 12, mtime: 100, oid: 1},
		{path: "cmd/tool/main.go", mode: 0o100755, size: 99, mtime: 200, oid: 2},
	}, "TREE")
	index, err := ReadSHA1(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(index.Entries) != 2 || !index.Current() {
		t.Fatalf("entries=%d current=%t", len(index.Entries), index.Current())
	}
	entry, found := index.Find("cmd/tool/main.go")
	if !found || !entry.Matches(99, 0o755, time.Unix(200, 17)) {
		t.Fatalf("entry=%+v found=%t", entry, found)
	}
	if _, found := index.Find("missing.go"); found {
		t.Fatal("missing path was found")
	}
}

func TestReadSHA1RejectsUnsupportedOrCorruptIndex(t *testing.T) {
	ordinary := []testEntry{{path: "a.go", mode: 0o100644, size: 12, mtime: 100, oid: 1}}
	for name, path := range map[string]string{
		"split index":    writeTestIndex(t, ordinary, "link"),
		"assume valid":   writeTestIndex(t, []testEntry{{path: "a.go", flags: 0x8000, mode: 0o100644}}, ""),
		"Git metadata":   writeTestIndex(t, []testEntry{{path: ".git/config", mode: 0o100644}}, ""),
		"nonregular":     writeTestIndex(t, []testEntry{{path: "link", mode: 0o120000}}, ""),
		"merge conflict": writeTestIndex(t, []testEntry{{path: "a.go", flags: 0x1000, mode: 0o100644}}, ""),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ReadSHA1(path); !errors.Is(err, ErrUnsupported) {
				t.Fatalf("error=%v", err)
			}
		})
	}
	corrupt := writeTestIndex(t, ordinary, "")
	// #nosec G304 -- corrupt is a path returned by this test's TempDir fixture.
	data, err := os.ReadFile(corrupt)
	if err != nil {
		t.Fatal(err)
	}
	data[12] ^= 1
	// #nosec G703 -- corrupt is a path returned by this test's TempDir fixture.
	if err := os.WriteFile(corrupt, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSHA1(corrupt); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("corrupt checksum error=%v", err)
	}
}
