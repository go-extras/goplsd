package dashboard

import (
	"io/fs"
	"os/exec"
	"path"
	"regexp"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestPageCode(t *testing.T) {
	c := qt.New(t)
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	// #nosec G204 -- the test runs a fixed file with the developer's own Node.
	output, err := exec.CommandContext(t.Context(), node, "--test", "testdata/page_test.mjs").CombinedOutput()
	c.Assert(err, qt.IsNil, qt.Commentf("%s", output))
}

// The content policy blocks these at run time. Finding them here is cheaper.
func TestPageLoadsNothingFromElsewhere(t *testing.T) {
	c := qt.New(t)
	address := regexp.MustCompile(`(?:https?:)?//[a-zA-Z0-9]`)
	files := 0
	err := fs.WalkDir(assets, "assets", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		files++
		data, err := fs.ReadFile(assets, name)
		if err != nil {
			return err
		}
		text := strings.ReplaceAll(string(data), "http://www.w3.org/2000/svg", "")
		c.Check(address.FindString(text), qt.Equals, "", qt.Commentf("%s", name))
		for _, banned := range []string{"innerHTML", "eval(", "document.write", "@import", " style=\""} {
			c.Check(text, qt.Not(qt.Contains), banned, qt.Commentf("%s", name))
		}
		c.Check([]string{".html", ".js", ".css", ".svg"}, qt.Contains, path.Ext(name))
		return nil
	})
	c.Assert(err, qt.IsNil)
	c.Assert(files > 5, qt.IsTrue)
}
