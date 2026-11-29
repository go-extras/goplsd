package ownerfs

import (
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/windows"
)

func TestOwnerDescriptorCreationAndInheritance(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	directory := filepath.Join(t.TempDir(), "private")
	c.Assert(Mkdir(directory), qt.IsNil)
	c.Assert(Check(directory, Directory), qt.IsNil)
	sd, err := windows.GetNamedSecurityInfo(directory, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	c.Assert(err, qt.IsNil)
	control, _, err := sd.Control()
	c.Assert(err, qt.IsNil)
	c.Assert(control&windows.SE_DACL_PROTECTED, qt.Not(qt.Equals), 0)
	file, err := Open(filepath.Join(directory, "registry.json"), os.O_RDWR|os.O_CREATE|os.O_EXCL)
	c.Assert(err, qt.IsNil)
	c.Assert(CheckHandle(windows.Handle(file.Fd()), File), qt.IsNil)
	_, err = file.Write([]byte("private configuration"))
	c.Assert(err, qt.IsNil)
	c.Assert(file.Close(), qt.IsNil)
	c.Assert(Check(filepath.Join(directory, "registry.json"), File), qt.IsNil)
	// A library-created child inherits the same restricted DACL; finalization
	// assigns the actual user even for an elevated token's default owner.
	child := filepath.Join(directory, "credential")
	c.Assert(os.WriteFile(child, []byte("private credential"), 0o600), qt.IsNil)
	c.Assert(Secure(child, File), qt.IsNil)
	c.Assert(Check(child, File), qt.IsNil)
}

func TestPublicACLAndReparseSubstitutionsAreRejected(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	directory := filepath.Join(t.TempDir(), "private")
	c.Assert(Mkdir(directory), qt.IsNil)
	path := filepath.Join(directory, "data")
	file, err := Open(path, os.O_RDWR|os.O_CREATE|os.O_EXCL)
	c.Assert(err, qt.IsNil)
	c.Assert(file.Close(), qt.IsNil)
	sid, err := CurrentSID()
	c.Assert(err, qt.IsNil)
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + sid.String() + ")(A;;FR;;;WD)")
	c.Assert(err, qt.IsNil)
	dacl, _, err := sd.DACL()
	c.Assert(err, qt.IsNil)
	c.Assert(windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil), qt.IsNil)
	c.Assert(Check(path, File), qt.ErrorIs, os.ErrPermission)
	c.Assert(Secure(path, File), qt.ErrorIs, os.ErrPermission)
	_, err = Open(path, os.O_RDONLY)
	c.Assert(err, qt.ErrorIs, os.ErrPermission)
	alias := filepath.Join(directory, "alias")
	c.Assert(os.Symlink(path, alias), qt.IsNil)
	c.Assert(Check(alias, File), qt.ErrorIs, os.ErrPermission)
	c.Assert(Check(path, Socket), qt.ErrorIs, os.ErrPermission)
}
