package ownerfs

import (
	"errors"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Kind distinguishes ordinary files, directories and native AF_UNIX reparse
// points. Other reparse points must never redirect a private runtime path.
type Kind uint8

const (
	File Kind = iota
	Directory
	Socket
)

const unixReparseTag = 0x80000023 // IO_REPARSE_TAG_AF_UNIX in the Windows SDK.

// CurrentSID obtains the process token user, not its possibly administrative
// default owner. No process-global impersonation is used.
func CurrentSID() (*windows.SID, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	return user.User.Sid.Copy()
}

func descriptor() (*windows.SECURITY_DESCRIPTOR, error) {
	sid, err := CurrentSID()
	if err != nil {
		return nil, err
	}
	// Protected DACL; new children inherit only this owner's full access.
	return windows.SecurityDescriptorFromString("O:" + sid.String() + "D:P(A;OICI;FA;;;" + sid.String() + ")")
}

// Mkdir creates a directory with its final owner and DACL atomically. It does
// not repair an existing directory or loosen its parent's access policy.
func Mkdir(path string) error {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	sd, err := descriptor()
	if err != nil {
		return err
	}
	attributes := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	return windows.CreateDirectory(name, &attributes)
}

// Open creates regular files with an explicit owner/DACL before they become
// visible. An existing file is checked, never silently repaired.
func Open(path string, flags int) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	sd, err := descriptor()
	if err != nil {
		return nil, err
	}
	attributes := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	access := uint32(windows.GENERIC_READ | windows.READ_CONTROL)
	if flags&os.O_RDWR != 0 {
		access |= windows.GENERIC_WRITE
	} else if flags&os.O_WRONLY != 0 {
		access = windows.GENERIC_WRITE | windows.READ_CONTROL
	}
	disposition := uint32(windows.OPEN_EXISTING)
	if flags&os.O_CREATE != 0 {
		disposition = windows.OPEN_ALWAYS
		if flags&os.O_EXCL != 0 {
			disposition = windows.CREATE_NEW
		}
	}
	handle, err := windows.CreateFile(name, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, &attributes, disposition, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	if err := CheckHandle(handle, File); err != nil {
		return nil, errors.Join(err, windows.CloseHandle(handle))
	}
	return os.NewFile(uintptr(handle), path), nil
}

func open(path string, access uint32) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateFile(name, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
}

// Check refuses unexpected owners, public/null ACLs and reparse substitutions.
func Check(path string, kind Kind) (err error) {
	handle, err := open(path, windows.READ_CONTROL)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, windows.CloseHandle(handle)) }()
	return CheckHandle(handle, kind)
}

// Stat materializes filesystem identity through a shared native handle, unlike
// path-based os.Stat whose Windows file-ID lookup is deferred until SameFile.
func Stat(path string, kind Kind) (info os.FileInfo, err error) {
	handle, err := open(path, windows.READ_CONTROL)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(handle), path)
	defer func() { err = errors.Join(err, file.Close()) }()
	if err := CheckHandle(handle, kind); err != nil {
		return nil, err
	}
	return file.Stat()
}

// CheckHandle verifies the opened object, so path replacement cannot change the
// object whose owner and permissions authorize a subsequent read or write.
func CheckHandle(handle windows.Handle, kind Kind) error {
	if err := checkType(handle, kind); err != nil {
		return err
	}
	sd, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	sid, err := CurrentSID()
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !owner.Equals(sid) {
		return os.ErrPermission
	}
	if kind == Directory {
		control, _, err := sd.Control()
		if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
			return os.ErrPermission
		}
	}
	return checkACL(sd, sid, kind == Directory)
}

func checkType(handle windows.Handle, kind Kind) error {
	var attributes struct {
		Attributes uint32
		ReparseTag uint32
	}
	// #nosec G103 -- FILE_ATTRIBUTE_TAG_INFO is exactly two DWORDs; the synchronous API receives the full live Go buffer and its checked size.
	if err := windows.GetFileInformationByHandleEx(handle, windows.FileAttributeTagInfo, (*byte)(unsafe.Pointer(&attributes)), uint32(unsafe.Sizeof(attributes))); err != nil {
		return err
	}
	directory := attributes.Attributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
	reparse := attributes.Attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
	switch kind {
	case Directory:
		if !directory || reparse {
			return os.ErrPermission
		}
	case File:
		if directory || reparse {
			return os.ErrPermission
		}
	case Socket:
		if directory || !reparse || attributes.ReparseTag != unixReparseTag {
			return os.ErrPermission
		}
	default:
		return os.ErrPermission
	}
	return nil
}

func checkACL(sd *windows.SECURITY_DESCRIPTOR, sid *windows.SID, directory bool) error {
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil || dacl.AceCount != 1 {
		return os.ErrPermission
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(dacl, 0, &ace); err != nil {
		return err
	}
	// A basic allow ACE is followed by a variable-length SID. GetAce obtains
	// the bounds-validated native entry; no object/callback ACE is interpreted.
	if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 || ace.Header.AceSize < uint16(unsafe.Sizeof(windows.ACCESS_ALLOWED_ACE{})) {
		return os.ErrPermission
	}
	// AF_UNIX bind cannot supply a descriptor. Its socket and library-created
	// child directories must inherit the same owner-only access from this ACE.
	const inheritance = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE
	if directory && (ace.Header.AceFlags&inheritance != inheritance || ace.Header.AceFlags&windows.NO_PROPAGATE_INHERIT_ACE != 0) {
		return os.ErrPermission
	}
	// #nosec G103 -- The native ACL API validates the ACE's bounds; its basic allow-ACE type/size was checked above before reading the embedded SID.
	allowed := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
	if !allowed.IsValid() || !allowed.Equals(sid) {
		return os.ErrPermission
	}
	const required = windows.FILE_GENERIC_READ | windows.FILE_GENERIC_WRITE | windows.DELETE | windows.WRITE_DAC | windows.WRITE_OWNER
	if uint32(ace.Mask)&required != required && uint32(ace.Mask)&windows.GENERIC_ALL == 0 {
		return os.ErrPermission
	}
	return nil
}

// Secure finalizes a fresh child created by a library that cannot accept a
// SECURITY_ATTRIBUTES argument. Its parent and existing DACL must already be
// owner-only; this function never turns a public file into trusted state.
func Secure(path string, kind Kind) (err error) {
	if err := Check(filepath.Dir(path), Directory); err != nil {
		return err
	}
	handle, err := open(path, windows.READ_CONTROL|windows.WRITE_DAC|windows.WRITE_OWNER)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, windows.CloseHandle(handle)) }()
	if err := checkType(handle, kind); err != nil {
		return err
	}
	sd, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	sid, err := CurrentSID()
	if err != nil {
		return err
	}
	if err := checkACL(sd, sid, kind == Directory); err != nil {
		return err
	}
	sd, err = descriptor()
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	if err := windows.SetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, sid, nil, dacl, nil); err != nil {
		return err
	}
	return CheckHandle(handle, kind)
}
