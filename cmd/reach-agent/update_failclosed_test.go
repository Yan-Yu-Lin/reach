package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeServiceManager makes the agent look systemd-managed and records what
// the updater does to it (astra Stage 5 P0-01).
type fakeServiceManager struct {
	restarts   int
	systemdRun []string
}

func useFakeSystemd(t *testing.T, scope string, haveSystemdRun bool, runErr error) *fakeServiceManager {
	t.Helper()
	f := &fakeServiceManager{}
	oldScope, oldLook, oldRun, oldRestart := agentSystemdScope, lookPath, runCommand, restartAgent
	t.Cleanup(func() { agentSystemdScope, lookPath, runCommand, restartAgent = oldScope, oldLook, oldRun, oldRestart })
	agentSystemdScope = func(reachInstallState) (string, error) { return scope, nil }
	lookPath = func(name string) (string, error) {
		if name == "systemd-run" && !haveSystemdRun {
			return "", exec.ErrNotFound
		}
		return "/usr/bin/" + name, nil
	}
	runCommand = func(name string, args ...string) ([]byte, error) {
		if strings.HasSuffix(name, "systemd-run") {
			f.systemdRun = append(f.systemdRun, strings.Join(args, " "))
			return []byte("Failed to start transient service unit"), runErr
		}
		return nil, errors.New("inactive") // systemctl is-active: no watcher unit
	}
	restartAgent = func(context.Context, reachInstallState) error { f.restarts++; return nil }
	return f
}

// commitFixture: an installed agent ("old"), a verified candidate and the
// state an update would record, in a private data dir.
func commitFixture(t *testing.T) (reachInstallState, *updateState, string, string, string) {
	t.Helper()
	dir := t.TempDir()
	agent := filepath.Join(dir, "reach-agent")
	cand := filepath.Join(dir, "candidate")
	if err := os.WriteFile(agent, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cand, []byte("candidate"), 0o755); err != nil {
		t.Fatal(err)
	}
	st := reachInstallState{AgentPath: agent, DataDir: dir, InstallMode: "system", ConfigPath: filepath.Join(dir, "agent.yaml")}
	now := time.Now().UTC()
	ust := &updateState{State: updPending, Attempt: "att1", Backup: filepath.Join(dir, "update-backups", "reach-agent.backup.att1"), AgentPath: agent, InstallMode: "system", CandidateVersion: "0.3.0", CandidateSHA256: sha256Hex("candidate"), CandidateSequence: 1_790_000_000, WasActive: true, InstalledAt: now.Format(time.RFC3339), Deadline: now.Add(5 * time.Minute).Format(time.RFC3339)}
	return st, ust, cand, ust.Backup, filepath.Join(dir, "update-rollback-att1.log")
}

func TestUpdateFailsClosedWithoutSystemdRun(t *testing.T) {
	for _, tc := range []struct {
		name    string
		have    bool
		runErr  error
		wantMsg string
	}{
		{"systemd-run missing", false, nil, "systemd-run is unavailable"},
		{"systemd-run fails", true, errors.New("exit status 1"), "could not start the rollback watcher"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := useFakeSystemd(t, "system", tc.have, tc.runErr)
			st, ust, cand, backup, logp := commitFixture(t)
			err := commitBinaryUpdate(context.Background(), st, updateBinaryOptions{RollbackAfter: 5 * time.Minute}, ust, releaseManifest{Sequence: 1_790_000_000, CreatedAt: "2026-11-29T00:00:00Z"}, cand, backup, logp)
			if err == nil || !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("err = %v, want %q", err, tc.wantMsg)
			}
			if f.restarts != 0 {
				t.Fatalf("agent restarted %d times without a surviving watcher", f.restarts)
			}
			if b, _ := os.ReadFile(st.AgentPath); string(b) != "old" {
				t.Fatalf("installed binary is %q, want the original back", b)
			}
			if s, _ := readUpdateState(st.DataDir); s == nil || s.State != updRolledBack {
				t.Fatalf("state = %+v, want rolled_back", s)
			}
		})
	}
}

// The normal systemd path: the watcher is its own transient unit, then the
// agent restarts on the candidate.
func TestUpdateArmsTransientUnitThenRestarts(t *testing.T) {
	f := useFakeSystemd(t, "system", true, nil)
	st, ust, cand, backup, logp := commitFixture(t)
	if err := commitBinaryUpdate(context.Background(), st, updateBinaryOptions{RollbackAfter: 5 * time.Minute}, ust, releaseManifest{Sequence: 1_790_000_000, CreatedAt: "2026-11-29T00:00:00Z"}, cand, backup, logp); err != nil {
		t.Fatal(err)
	}
	if len(f.systemdRun) != 1 || !strings.Contains(f.systemdRun[0], "--unit=reach-agent-rollback-att1") || !strings.Contains(f.systemdRun[0], "--rollback-watcher") {
		t.Fatalf("systemd-run calls = %q", f.systemdRun)
	}
	if f.restarts != 1 {
		t.Fatalf("restarts = %d", f.restarts)
	}
	if b, _ := os.ReadFile(st.AgentPath); string(b) != "candidate" {
		t.Fatalf("installed binary is %q", b)
	}
}

// A pending update found at startup whose watcher cannot be re-armed is
// rolled back now, not left running unprotected.
func TestResumeRollsBackWhenWatcherCannotBeRearmed(t *testing.T) {
	f := useFakeSystemd(t, "system", false, nil)
	dir, agent := pendingUpdateFixture(t)
	st, _ := readUpdateState(dir)
	st.Deadline = time.Now().Add(4 * time.Minute).UTC().Format(time.RFC3339) // not expired
	if err := writeUpdateState(dir, st); err != nil {
		t.Fatal(err)
	}
	resumeInterruptedUpdate(context.Background(), reachInstallState{DataDir: dir, AgentPath: agent, InstallMode: "system"}, t.Logf)
	if agentBytes(t, agent) != "old" {
		t.Fatal("unprotected pending update left installed")
	}
	if f.restarts != 1 {
		t.Fatalf("restarts = %d, want 1 (onto the restored binary)", f.restarts)
	}
}

// Same for an update started by an older agent (legacy flag).
func TestLegacyResumeRollsBackWhenWatcherCannotBeArmed(t *testing.T) {
	f := useFakeSystemd(t, "system", true, errors.New("exit status 1"))
	dir := t.TempDir()
	agent := filepath.Join(dir, "reach-agent")
	backup := filepath.Join(dir, "update-backups", "reach-agent.backup.20261129T000000Z")
	if err := os.MkdirAll(filepath.Dir(backup), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(agent, []byte("new"), 0o755)
	_ = os.WriteFile(backup, []byte("old"), 0o755)
	flag := "backup=" + backup + "\ninstalled_at=" + time.Now().UTC().Format(time.RFC3339) + "\ncandidate_version=x\n"
	if err := os.WriteFile(filepath.Join(dir, "update-confirm-required"), []byte(flag), 0o600); err != nil {
		t.Fatal(err)
	}
	resumeInterruptedUpdate(context.Background(), reachInstallState{DataDir: dir, AgentPath: agent, InstallMode: "system"}, t.Logf)
	if agentBytes(t, agent) != "old" {
		t.Fatal("legacy update left installed without a watcher")
	}
	if _, err := os.Stat(filepath.Join(dir, "update-confirm-required")); err == nil {
		t.Fatal("legacy flag still present")
	}
	if f.restarts != 1 {
		t.Fatalf("restarts = %d", f.restarts)
	}
}

// Not systemd-managed (launchd, cron/detached): a detached watcher survives
// the restart, so it is still used.
func TestDetachedWatcherOutsideSystemd(t *testing.T) {
	f := useFakeSystemd(t, "", false, nil)
	st, _, _, _, logp := commitFixture(t)
	tr, err := exec.LookPath("true")
	if err != nil {
		t.Skip("no true binary")
	}
	st.AgentPath = tr
	if err := startRollbackWatcher(st, "att1", logp, time.Minute); err != nil {
		t.Fatalf("detached watcher refused outside systemd: %v", err)
	}
	if len(f.systemdRun) != 0 {
		t.Fatal("systemd-run used outside systemd")
	}
}
