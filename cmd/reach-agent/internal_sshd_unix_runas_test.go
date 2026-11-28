//go:build !windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"reflect"
	"strings"
	"testing"
)

func TestFilterClientEnvDropsIdentityAndLoader(t *testing.T) {
	got := filterClientEnv([]string{"LANG=C", "HOME=/root", "LD_PRELOAD=x", "DYLD_INSERT_LIBRARIES=y", "PATH=/evil", "TERM=xterm"})
	if !reflect.DeepEqual(got, []string{"LANG=C", "TERM=xterm"}) {
		t.Fatalf("filtered env = %v", got)
	}
}

func TestLookupRunAsRefusesRoot(t *testing.T) {
	if _, err := lookupRunAs("root"); err == nil {
		t.Fatal("run-as root accepted")
	}
	me, err := user.Current()
	if err != nil || me.Uid == "0" {
		t.Skip("needs a non-root current user")
	}
	c, err := lookupRunAs(me.Username)
	if err != nil {
		t.Fatal(err)
	}
	if c.home == "" || c.name != me.Username {
		t.Fatalf("cred = %+v", c)
	}
}

// The real privilege drop, in a child process (set*id cannot be undone in
// the test binary). Needs root, so it runs in the Linux container lab.
func TestDropInternalSSHDPrivilegesWhenRoot(t *testing.T) {
	if os.Getenv("REACH_DROP_CHILD") == "1" {
		u := os.Getenv("REACH_DROP_USER")
		acct, err := dropInternalSSHDPrivileges(u)
		if err != nil {
			fmt.Println("ERR", err)
			os.Exit(3)
		}
		fmt.Println("UID", os.Getuid(), os.Geteuid(), os.Getgid(), acct.name)
		os.Exit(0)
	}
	if os.Geteuid() != 0 {
		t.Skip("requires root")
	}
	u, err := user.Lookup("nobody")
	if err != nil {
		t.Skip("no nobody user")
	}
	cmd := exec.Command(os.Args[0], "-test.run", "^TestDropInternalSSHDPrivilegesWhenRoot$")
	cmd.Env = append(os.Environ(), "REACH_DROP_CHILD=1", "REACH_DROP_USER="+u.Username)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	want := fmt.Sprintf("UID %s %s %s %s", u.Uid, u.Uid, u.Gid, u.Username)
	if !strings.Contains(string(out), want) {
		t.Fatalf("child printed %q, want %q", out, want)
	}
}

// A root target user means no drop at all (and sessions are allowed).
func TestDropToRootIsNoDrop(t *testing.T) {
	acct, err := dropInternalSSHDPrivileges("root")
	if err != nil || acct != nil {
		t.Fatalf("drop to root = %v, %v", acct, err)
	}
	if got := internalSSHDRunAs(installOptions{InstallMode: "system", TargetUser: "root"}); got != "" {
		t.Fatalf("system install for root got run_as %q", got)
	}
}
