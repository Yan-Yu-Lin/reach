package main

import "testing"

func TestWindowsKeyPaths(t *testing.T) {
	for _, bad := range []string{`.ssh\authorized_keys`, `C:authorized_keys`, `\\server\share\authorized_keys`, `\\?\C:\authorized_keys`, `C:\home\..\authorized_keys`, `C:\home.\authorized_keys`, `C:\a:b\authorized_keys`, `C:\a\authorized_keys:stream`, `C:\a\other`, `C:\\authorized_keys`, "C:\\a\x00b\\authorized_keys"} {
		if _, err := windowsKeyParts(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	for _, ok := range []string{`C:\Users\一些字\.ssh\authorized_keys`, `D:/ProgramData/ssh/administrators_authorized_keys`} {
		if _, err := windowsKeyParts(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
}
