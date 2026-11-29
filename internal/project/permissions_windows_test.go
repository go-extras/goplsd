package project

import (
	"testing"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/windows"

	"github.com/go-extras/goplsd/internal/ownerfs"
)

func makePublicDirectory(t *testing.T, path string) {
	t.Helper()
	c := qt.New(t)
	sid, err := ownerfs.CurrentSID()
	c.Assert(err, qt.IsNil)
	sd, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;" + sid.String() + ")(A;OICI;FR;;;WD)")
	c.Assert(err, qt.IsNil)
	dacl, _, err := sd.DACL()
	c.Assert(err, qt.IsNil)
	c.Assert(windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil), qt.IsNil)
}
