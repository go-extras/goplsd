//go:build unix

package watch

import (
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"

	"github.com/go-extras/goplsd/internal/contract"
)

func TestCheckoutLinkRefusesSpecialFiles(t *testing.T) {
	c := qt.New(t)
	fixture := newLinkedCheckout(t)
	c.Assert(unix.Mkfifo(fixture.path("tests/ex/pipe"), 0o600), qt.IsNil)
	symlink(t, filepath.FromSlash("../tests/ex/pipe"), fixture.link)
	_, err := Scan(t.Context(), fixture.options)
	assertCode(t, err, contract.CodePermissionDenied)
}

// Windows drops the trailing component before it follows the link, so the same
// text names the regular file there.
func TestCheckoutLinkRefusesAFileUsedAsADirectory(t *testing.T) {
	fixture := newLinkedCheckout(t)
	symlink(t, "../tests/ex/example_test.go/.", fixture.link)
	_, err := Scan(t.Context(), fixture.options)
	assertCode(t, err, contract.CodePermissionDenied)
}
