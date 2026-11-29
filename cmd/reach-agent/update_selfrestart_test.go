//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// astra Stage 5 R-P0-A, reproduced in a real child process: a user install
// that left ~/.config/systemd/user/reach-agent.service behind but runs
// through the cron/detached fallback (no user bus), with an unconfirmed
// update started by an older agent. Startup recovery cannot arm a watcher,
// restores the backup and restarts. Before the fix the restart signalled
// the PID in the PID file -- this very process -- and died before starting
// a replacement. Now the daemon replaces its own image (re-exec) and the
// restored binary runs.
func TestStartupRollbackDoesNotKillItself(t *testing.T) {
	if os.Getenv("REACH_SELFRESTART_CHILD") == "1" {
		selfRestartChild()
		return
	}
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	unitDir := filepath.Join(home, ".config", "systemd", "user")
	if err := os.MkdirAll(unitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// The stale unit file the old detector trusted.
	if err := os.WriteFile(filepath.Join(unitDir, "reach-agent.service"), []byte("[Service]\nExecStart=/x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(dir, "data")
	if err := os.MkdirAll(filepath.Join(data, "update-backups"), 0o700); err != nil {
		t.Fatal(err)
	}
	// The "restored binary": a script that records that it ran.
	marker := filepath.Join(dir, "replacement-ran")
	backup := filepath.Join(data, "update-backups", "reach-agent.backup.20261129T000000Z")
	if err := os.WriteFile(backup, []byte("#!/bin/sh\necho ran > '"+marker+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	agent := filepath.Join(dir, "reach-agent")
	if err := os.WriteFile(agent, []byte("candidate"), 0o755); err != nil {
		t.Fatal(err)
	}
	flag := "backup=" + backup + "\ninstalled_at=" + time.Now().UTC().Format(time.RFC3339) + "\ncandidate_version=x\n"
	if err := os.WriteFile(filepath.Join(data, "update-confirm-required"), []byte(flag), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run", "^TestStartupRollbackDoesNotKillItself$")
	cmd.Env = append(os.Environ(), "REACH_SELFRESTART_CHILD=1", "HOME="+home, "REACH_T_DATA="+data, "REACH_T_AGENT="+agent)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("daemon process ended with %v (killed itself?)\n%s", err, out)
	}
	if b, _ := os.ReadFile(marker); strings.TrimSpace(string(b)) != "ran" {
		t.Fatalf("the restored binary never ran; child output:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(data, "update-confirm-required")); err == nil {
		t.Fatal("legacy flag still present")
	}
}

// selfRestartChild is the "daemon": its own PID in the PID file, the same
// signal handling as the agent, Linux with systemctl present but no user
// bus, and systemd-run failing.
func selfRestartChild() {
	data, agent := os.Getenv("REACH_T_DATA"), os.Getenv("REACH_T_AGENT")
	pidFile := filepath.Join(data, "reach-agent.pid")
	_ = os.WriteFile(pidFile, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o600)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	agentGOOS = "linux"
	lookPath = func(name string) (string, error) { return "/usr/bin/" + name, nil }
	runCommand = func(name string, args ...string) ([]byte, error) {
		// systemctl --user ...: "Failed to connect to bus"; systemd-run too.
		return []byte("Failed to connect to user scope bus"), errors.New("exit status 1")
	}
	inDaemonProcess = true
	// Real restartReachAgent / restartDetachedAgent; only exec is observed:
	// run the image that would replace this process, then exit as exec would.
	reexec = func(path string, argv, env []string) error {
		if err := exec.Command(path).Run(); err != nil {
			return err
		}
		os.Exit(0)
		return nil
	}
	st := reachInstallState{AgentPath: agent, DataDir: data, InstallMode: "user", ConfigPath: filepath.Join(data, "agent.yaml"), PIDFile: pidFile}
	resumeInterruptedUpdate(ctx, st, func(f string, a ...any) { fmt.Printf(f+"\n", a...) })
	// Reaching this line means no restart happened at all.
	fmt.Println("recovery returned without restarting")
	os.Exit(4)
}

// The watcher decision and the restart decision come from the same answer.
func TestManagerDecisionFollowsSystemdNotUnitFiles(t *testing.T) {
	oldGOOS, oldLook, oldRun := agentGOOS, lookPath, runCommand
	t.Cleanup(func() { agentGOOS, lookPath, runCommand = oldGOOS, oldLook, oldRun })
	agentGOOS = "linux"
	lookPath = func(name string) (string, error) { return "/usr/bin/" + name, nil }
	var calls []string
	reply := func(out string, err error) {
		runCommand = func(name string, args ...string) ([]byte, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			if len(args) > 0 && (args[0] == "show" || (args[0] == "--user" && args[1] == "show")) {
				return []byte(out), err
			}
			return nil, nil
		}
	}
	user := reachInstallState{InstallMode: "user"}
	// A stale user unit file exists in every case below; only systemd's
	// answer may decide.
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".config", "systemd", "user"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".config", "systemd", "user", "reach-agent.service"), []byte("[Service]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	reply("", errors.New("Failed to connect to bus")) // no user manager
	if s, err := agentSystemdScope(user); s != "" || err != nil {
		t.Fatalf("no user bus -> %q %v, want detached", s, err)
	}
	reply("LoadState=not-found\nActiveState=inactive\n", nil)
	if s, _ := agentSystemdScope(user); s != "" {
		t.Fatalf("unit not loaded -> %q", s)
	}
	reply("LoadState=loaded\nActiveState=inactive\n", nil) // stale file, cron runs it
	if s, _ := agentSystemdScope(user); s != "" {
		t.Fatalf("loaded but inactive -> %q", s)
	}
	reply("LoadState=loaded\nActiveState=active\n", nil)
	if s, _ := agentSystemdScope(user); s != "user" {
		t.Fatalf("active user unit -> %q", s)
	}
	// restartReachAgent follows the same answer: systemctl --user restart,
	// and a failing systemctl is an error, not a PID-file fallback.
	calls = nil
	if err := restartReachAgent(context.Background(), user); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || calls[1] != "systemctl --user restart reach-agent.service" {
		t.Fatalf("restart calls = %q", calls)
	}
	runCommand = func(name string, args ...string) ([]byte, error) {
		if args[1] == "show" {
			return []byte("LoadState=loaded\nActiveState=active\n"), nil
		}
		return []byte("boom"), errors.New("exit status 1")
	}
	if err := restartReachAgent(context.Background(), user); err == nil {
		t.Fatal("failing systemctl --user restart fell back instead of failing")
	}
}
