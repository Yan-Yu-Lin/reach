//go:build windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsKeyReplacement(t *testing.T) {
	root := t.TempDir()
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"authorized_keys", "administrators_authorized_keys"} {
		t.Run(name, func(t *testing.T) {
			if name == "administrators_authorized_keys" && !windows.GetCurrentProcessToken().IsElevated() {
				t.Skip("administrator keys are readable only by SYSTEM and elevated admins")
			}
			path := filepath.Join(root, "ssh", name)
			if b, e := readAuthorizedKeysFile(path); b != nil || e != nil {
				t.Fatal("missing file", e)
			}
			var acct keyFileAccount
			for _, value := range []string{"first", "second"} {
				if value == "second" && name == "authorized_keys" && !u.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
					// Exercise the explicit target used during a real key sync.
					account, domain, _, err := u.User.Sid.LookupAccount("")
					if err != nil {
						t.Fatal(err)
					}
					acct = keyFileAccount{User: domain + "\\" + account, Strict: true}
				}
				if err := writeAuthorizedKeysFile(path, acct, []byte(value)); err != nil {
					t.Fatal(err)
				}
				b, e := readAuthorizedKeysFile(path)
				if e != nil || string(b) != value {
					t.Fatalf("readback failed: %v", e)
				}
				sd, e := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
				if e != nil {
					t.Fatal(e)
				}
				sid := ""
				if name == "authorized_keys" {
					sid = u.User.Sid.String()
				}
				want, e := windows.SecurityDescriptorFromString(windowsKeysDACL(sid))
				if e != nil {
					t.Fatal(e)
				}
				if sd.String() != want.String() {
					t.Fatal("wrong or inherited DACL")
				}
			}
		})
	}
}

func TestWindowsKeyRefusalPreservesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "authorized_keys")
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeAuthorizedKeysFile(path, keyFileAccount{Strict: true}, []byte("new")); err == nil {
		t.Fatal("missing system target accepted")
	}
	// Denying delete sharing forces the rename to fail after the temp write.
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := writeAuthorizedKeysFile(path, keyFileAccount{}, []byte("new")); err == nil {
		t.Fatal("replaced locked target")
	}
	if b, e := os.ReadFile(path); e != nil || string(b) != "old" {
		t.Fatal("original changed", e)
	}
	if entries, e := os.ReadDir(dir); e != nil || len(entries) != 1 {
		t.Fatal("temporary file leaked", e)
	}
}

func TestWindowsKeyPinnedParents(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".ssh")
	path := filepath.Join(dir, "authorized_keys")
	p, _, err := openKeyParents(path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	for _, d := range []string{home, dir} {
		if e := os.Rename(d, d+".moved"); !errors.Is(e, windows.ERROR_SHARING_VIOLATION) && !errors.Is(e, windows.ERROR_ACCESS_DENIED) {
			t.Fatalf("expected pinned directory; got %v", e)
		}
	}
}

func TestWindowsKeyRejectsJunctionAndLinks(t *testing.T) {
	root := t.TempDir()
	other := filepath.Join(root, "other")
	if err := os.Mkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(other, "authorized_keys")
	if err := os.WriteFile(sentinel, []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	junction := filepath.Join(root, ".ssh")
	if e := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", junction, other).Run(); e != nil {
		t.Fatal(e)
	}
	hard := filepath.Join(root, "authorized_keys")
	if err := os.Link(sentinel, hard); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(junction, "authorized_keys"), hard} {
		if _, e := readAuthorizedKeysFile(path); e == nil {
			t.Error("unsafe read accepted")
		}
		if e := writeAuthorizedKeysFile(path, keyFileAccount{}, []byte("new")); e == nil {
			t.Error("unsafe target accepted")
		}
	}
	if b, e := os.ReadFile(sentinel); e != nil || string(b) != "unchanged" {
		t.Fatal("sentinel changed", e)
	}
}
