//go:build !windows

package main

import (
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	osuser "os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/creack/pty"
	gliderssh "github.com/gliderlabs/ssh"
)

func handleShellSession(s gliderssh.Session, shellOverride string, acct *sessionAccount) {
	shell := resolveShell(shellOverride)
	env := minimalShellEnv(shell)
	var dir string
	if acct != nil {
		// The whole internal-sshd already runs as this account (it dropped
		// privileges at startup); the session simply inherits it.
		if acct.shell != "" && shellOverride == "" {
			shell = acct.shell
		}
		env = []string{"SHELL=" + shell, "HOME=" + acct.home, "USER=" + acct.name, "LOGNAME=" + acct.name, "PATH=/usr/local/bin:/usr/bin:/bin"}
		dir = acct.home
	}
	cmd := exec.CommandContext(s.Context(), shell)
	if raw := strings.TrimSpace(s.RawCommand()); raw != "" {
		cmd = exec.CommandContext(s.Context(), shell, "-c", raw)
	}
	cmd.Env = append(env, filterClientEnv(s.Environ())...)
	if dir != "" {
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			cmd.Dir = dir
		}
	}

	ptyReq, winCh, isPty := s.Pty()
	if isPty {
		if ptyReq.Term != "" {
			cmd.Env = append(cmd.Env, "TERM="+ptyReq.Term)
		}
		f, err := pty.Start(cmd)
		if err != nil {
			log.Printf("internal-sshd pty start failed: %v", err)
			_ = s.Exit(1)
			return
		}
		defer f.Close()
		_ = setPTYWindow(f, ptyReq.Window)
		go func() {
			defer recoverLog("internal-sshd pty resize goroutine")
			for w := range winCh {
				_ = setPTYWindow(f, w)
			}
		}()
		go func() {
			defer recoverLog("internal-sshd stdin copy goroutine")
			_, _ = io.Copy(f, s)
		}()
		_, _ = io.Copy(s, f)
		_ = cmd.Wait()
		_ = s.Exit(commandExitCode(cmd))
		return
	}

	cmd.Stdin = s
	cmd.Stdout = s
	cmd.Stderr = s.Stderr()
	_ = cmd.Run()
	_ = s.Exit(commandExitCode(cmd))
}

func setPTYWindow(f *os.File, w gliderssh.Window) error {
	if w.Width <= 0 || w.Height <= 0 {
		return nil
	}
	return pty.Setsize(f, &pty.Winsize{Rows: uint16(w.Height), Cols: uint16(w.Width)})
}

func lookupRunAs(name string) (*sessionAccount, error) {
	u, err := osuser.Lookup(name)
	if err != nil {
		return nil, err
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return nil, err
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return nil, err
	}
	if uid == 0 {
		return nil, fmt.Errorf("refusing to run sessions as root via --run-as")
	}
	c := &sessionAccount{name: u.Username, home: u.HomeDir, uid: uint32(uid), gid: uint32(gid)}
	if gids, err := u.GroupIds(); err == nil {
		for _, g := range gids {
			if n, err := strconv.ParseUint(g, 10, 32); err == nil {
				c.groups = append(c.groups, uint32(n))
			}
		}
	}
	c.shell = loginShell(u.Username)
	return c, nil
}

// dropInternalSSHDPrivileges turns a root internal-sshd into runAs for the
// rest of its life, so the code that parses SSH packets, checks keys and
// handles channels is not root (daybreak round 3 P2-D). Called after the
// host key was read and the loopback listener opened. runAs == "" keeps the
// current account (user installs, or a target user that is root).
func dropInternalSSHDPrivileges(runAs string) (*sessionAccount, error) {
	if runAs == "" {
		return nil, nil
	}
	if u, err := osuser.Lookup(runAs); err == nil && u.Uid == "0" {
		// The operator asked for root on this machine (target user root);
		// there is nobody to drop to. Installs since Stage 5 write no
		// run_as in that case; this keeps an older config working.
		log.Printf("internal-sshd: run-as %s is root; sessions run as root", runAs)
		return nil, nil
	}
	if os.Geteuid() != 0 {
		return nil, fmt.Errorf("--run-as %s needs a root internal-sshd", runAs)
	}
	acct, err := lookupRunAs(runAs)
	if err != nil {
		return nil, fmt.Errorf("run-as %s: %w", runAs, err)
	}
	groups := make([]int, 0, len(acct.groups)+1)
	groups = append(groups, int(acct.gid))
	for _, g := range acct.groups {
		if g != acct.gid {
			groups = append(groups, int(g))
		}
	}
	// Go applies these to every thread (Linux, Go >= 1.16); on macOS
	// set*id is process-wide.
	if err := syscall.Setgroups(groups); err != nil {
		return nil, fmt.Errorf("setgroups: %w", err)
	}
	if err := syscall.Setgid(int(acct.gid)); err != nil {
		return nil, fmt.Errorf("setgid: %w", err)
	}
	if err := syscall.Setuid(int(acct.uid)); err != nil {
		return nil, fmt.Errorf("setuid: %w", err)
	}
	if os.Getuid() == 0 || os.Geteuid() == 0 || os.Getegid() != int(acct.gid) {
		return nil, fmt.Errorf("still privileged after dropping to %s", runAs)
	}
	if err := syscall.Setuid(0); err == nil {
		return nil, fmt.Errorf("could regain root after dropping to %s", runAs)
	}
	setNoNewPrivs()
	return acct, nil
}

// loginShell reads the account's shell from /etc/passwd (best effort).
func loginShell(name string) string {
	b, err := os.ReadFile("/etc/passwd")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Split(line, ":")
		if len(f) == 7 && f[0] == name {
			sh := strings.TrimSpace(f[6])
			if st, err := os.Stat(sh); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
				return sh
			}
		}
	}
	return ""
}

// filterClientEnv drops client-supplied variables that would let a session
// change who it runs as or what the loader does.
func filterClientEnv(env []string) []string {
	var out []string
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		switch {
		case k == "HOME", k == "USER", k == "LOGNAME", k == "SHELL", k == "PATH",
			strings.HasPrefix(k, "LD_"), strings.HasPrefix(k, "DYLD_"):
			continue
		}
		out = append(out, kv)
	}
	return out
}

// openAuthorizedKeysSource keeps a handle on the directory that holds
// authFile, opened before privileges are dropped. The dropped process then
// re-reads the file relative to that handle on every login, so it needs
// search permission on that one directory only, not on the root-only
// directories above it. The file itself is opened without following
// symlinks.
func openAuthorizedKeysSource(authFile string) (authorizedKeysSource, error) {
	dir, name := filepath.Split(filepath.Clean(authFile))
	dfd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", dir, err)
	}
	return func() (*os.File, error) {
		fd, err := unix.Openat(dfd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
		if err != nil {
			return nil, fmt.Errorf("open %s: %w", authFile, err)
		}
		f := os.NewFile(uintptr(fd), authFile)
		if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
			_ = f.Close()
			return nil, fmt.Errorf("%s is not a regular file", authFile)
		}
		return f, nil
	}, nil
}

// shareInternalSSHDDir lets runAs search (not list or write) the root-owned
// internal-sshd directory: root:<gid> 0710. The host key inside stays root
// 0600; authorized_keys is root:<gid> 0640.
func shareInternalSSHDDir(dir, runAs string) error {
	if os.Geteuid() != 0 || runAs == "" {
		return nil
	}
	_, g := lookupUIDGID(runAs)
	gid, err := strconv.Atoi(g)
	if g == "" || err != nil {
		return fmt.Errorf("unknown group for %s", runAs)
	}
	st, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is not a real directory", dir)
	}
	if err := os.Lchown(dir, 0, gid); err != nil {
		return err
	}
	return os.Chmod(dir, 0o710)
}
