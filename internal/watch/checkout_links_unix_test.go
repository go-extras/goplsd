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
