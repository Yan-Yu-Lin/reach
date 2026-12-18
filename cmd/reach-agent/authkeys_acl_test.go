package main

import "testing"

func TestWindowsKeysDACL(t *testing.T) {
	for _, sid := range []string{"", "S-1-5-18", "S-1-5-21-1-2-3-1001"} {
		want := "D:P(A;;FA;;;SY)(A;;FA;;;BA)"
		if sid == "S-1-5-21-1-2-3-1001" {
			want += "(A;;FA;;;S-1-5-21-1-2-3-1001)"
		}
		if got := windowsKeysDACL(sid); got != want {
			t.Errorf("unexpected DACL: %s", got)
		}
	}
}
