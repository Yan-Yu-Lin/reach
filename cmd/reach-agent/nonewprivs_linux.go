//go:build linux

package main

import "golang.org/x/sys/unix"

// setNoNewPrivs: nothing the dropped internal-sshd starts can gain
// privileges through setuid binaries or file capabilities.
func setNoNewPrivs() { _ = unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) }
