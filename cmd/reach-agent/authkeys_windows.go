//go:build windows

package main

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Open just the volume root by name. Pin every directory without delete
// sharing until the leaf is opened or the replacement is complete.
type keyParents []windows.Handle

func (p keyParents) close() {
	for i := len(p) - 1; i >= 0; i-- {
		windows.CloseHandle(p[i])
	}
}
func (p keyParents) dir() windows.Handle { return p[len(p)-1] }

func openKeyParents(path string, create bool) (keyParents, string, error) {
	parts, err := windowsKeyParts(path)
	if err != nil {
		return nil, "", err
	}
	root := path[:2] + `\`
	drive, _ := windows.UTF16PtrFromString(root)
	if windows.GetDriveType(drive) != windows.DRIVE_FIXED {
		return nil, "", errors.New("key path must be on a fixed local drive")
	}
	parents := make(keyParents, 0, len(parts))
	var parent windows.Handle
	for i := range parts {
		name := `\??\` + root
		disp := uint32(windows.FILE_OPEN)
		if i > 0 {
			name = parts[i-1]
			if !filepath.IsLocal(name) {
				parents.close()
				return nil, "", errors.New("invalid directory name")
			}
			if create && i == len(parts)-1 {
				disp = windows.FILE_OPEN_IF
			}
		}
		parent, err = keyOpen(parent, name, windows.FILE_TRAVERSE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, disp, windows.FILE_DIRECTORY_FILE, nil)
		if err != nil {
			parents.close()
			return nil, "", err
		}
		parents = append(parents, parent)
	}
	return parents, parts[len(parts)-1], nil
}

func keyOpen(parent windows.Handle, name string, access, share, disp, kind uint32, sd *windows.SECURITY_DESCRIPTOR) (windows.Handle, error) {
	n, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return 0, err
	}
	oa := windows.OBJECT_ATTRIBUTES{RootDirectory: parent, ObjectName: n, Attributes: windows.OBJ_CASE_INSENSITIVE, SecurityDescriptor: sd}
	oa.Length = uint32(unsafe.Sizeof(oa))
	var h windows.Handle
	var io windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&h, access|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, &oa, &io, nil, 0, share, disp, kind|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	if err != nil {
		if err == windows.STATUS_OBJECT_NAME_NOT_FOUND || err == windows.STATUS_OBJECT_PATH_NOT_FOUND {
			return 0, os.ErrNotExist
		}
		return 0, fmt.Errorf("open key component %q: %w", name, err)
	}
	var info windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(h, &info); err == nil {
		if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || (kind == windows.FILE_NON_DIRECTORY_FILE && info.NumberOfLinks != 1) {
			err = fmt.Errorf("refusing reparse point or linked key file: %q", name)
		}
	}
	if err != nil {
		windows.CloseHandle(h)
		return 0, err
	}
	return h, nil
}

func (p keyParents) leaf(name string) (windows.Handle, error) {
	return keyOpen(p.dir(), name, windows.FILE_READ_DATA, windows.FILE_SHARE_READ|windows.FILE_SHARE_DELETE, windows.FILE_OPEN, windows.FILE_NON_DIRECTORY_FILE, nil)
}

func openWindowsKeys(path string) (*os.File, error) {
	p, name, err := openKeyParents(path, false)
	if err != nil {
		return nil, err
	}
	defer p.close()
	h, err := p.leaf(name)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

func readAuthorizedKeysFile(authFile string) ([]byte, error) {
	f, err := openWindowsKeys(authFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b := make([]byte, maxAuthorizedKeysBytes+1)
	n, err := ioReadFull(f, b)
	if err != nil {
		return nil, err
	}
	if n > maxAuthorizedKeysBytes {
		return nil, fmt.Errorf("refusing %s: larger than %d bytes", authFile, maxAuthorizedKeysBytes)
	}
	return b[:n], nil
}

func keyDescriptor(name string, acct keyFileAccount) (*windows.SECURITY_DESCRIPTOR, error) {
	var sid string
	if !strings.EqualFold(name, "administrators_authorized_keys") {
		if acct.User != "" {
			user, _, kind, err := windows.LookupSID("", acct.User)
			if err != nil {
				return nil, err
			}
			if kind != windows.SidTypeUser {
				return nil, errors.New("expected Windows user account")
			}
			sid = user.String()
		} else {
			if acct.Strict {
				return nil, errors.New("missing target account for system key write")
			}
			u, err := windows.GetCurrentProcessToken().GetTokenUser()
			if err != nil {
				return nil, err
			}
			sid = u.User.Sid.String()
		}
		if sid == "" {
			return nil, errors.New("missing Windows user SID")
		}
	}
	return windows.SecurityDescriptorFromString(windowsKeysDACL(sid))
}

func writeAuthorizedKeysFile(path string, acct keyFileAccount, content []byte) (err error) {
	p, name, err := openKeyParents(path, true)
	if err != nil {
		return err
	}
	defer p.close()
	sd, err := keyDescriptor(name, acct)
	if err != nil {
		return err
	}
	var nonce [16]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return err
	}
	tmp := fmt.Sprintf(".reach-%x.tmp", nonce)
	h, err := keyOpen(p.dir(), tmp, windows.FILE_GENERIC_WRITE|windows.READ_CONTROL|windows.DELETE, 0, windows.FILE_CREATE, windows.FILE_NON_DIRECTORY_FILE, sd)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(h), tmp)
	defer f.Close()
	committed := false
	defer func() {
		if !committed {
			// Never clean up by name: it might no longer refer to this object.
			var io windows.IO_STATUS_BLOCK
			remove := byte(1)
			err = errors.Join(err, windows.NtSetInformationFile(h, &io, &remove, 1, windows.FileDispositionInformation))
		}
	}()
	// Verify the protected DACL on the actual handle before writing any data.
	got, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	if want := sd.String(); want == "" || got.String() != want {
		return errors.New("unexpected key file DACL")
	}
	if _, err = f.Write(content); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if old, e := p.leaf(name); e == nil {
		windows.CloseHandle(old)
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	// Replacement operates on a directory entry, never by following the old
	// leaf. The source is the still-exclusive temp handle, not its path.
	if err = renameKey(h, p.dir(), name); err != nil {
		return err
	}
	committed = true
	var buf [windows.MAX_LONG_PATH]uint16
	n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
	if err != nil {
		return err
	}
	if n >= uint32(len(buf)) || !strings.EqualFold(windows.UTF16ToString(buf[:n]), `\\?\`+filepath.FromSlash(path)) {
		return errors.New("unexpected key file path after replacement")
	}
	return nil
}

func renameKey(h, dir windows.Handle, name string) error {
	// FILE_RENAME_INFORMATION, naturally aligned on both Windows targets.
	var info struct {
		Replace uint32
		Root    windows.Handle
		Length  uint32
		Name    [256]uint16
	}
	s, err := windows.UTF16FromString(name)
	if err != nil {
		return err
	}
	if len(s) > len(info.Name) {
		return errors.New("key file name too long")
	}
	info.Replace = windows.FILE_RENAME_REPLACE_IF_EXISTS
	info.Root = dir
	info.Length = uint32(len(s)-1) * 2
	copy(info.Name[:], s)
	var io windows.IO_STATUS_BLOCK
	return windows.NtSetInformationFile(h, &io, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Offsetof(info.Name))+info.Length, windows.FileRenameInformation)
}
