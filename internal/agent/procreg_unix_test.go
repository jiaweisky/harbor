//go:build !windows

package agent_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jiaweisky/harbor/internal/agent"
)

// startGrouped starts a long-running process in its own group and records it as
// Harbor would, returning the command and its group id.
func startGrouped(t *testing.T, dir, binary string) (*exec.Cmd, int) {
	t.Helper()
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot spawn sleep: %v", err)
	}
	pgid := cmd.Process.Pid
	rec, err := json.Marshal(map[int]string{pgid: binary})
	if err != nil {
		t.Fatal(err)
	}
	// A record left by a crashed instance: its owning PID is no longer alive.
	if err := os.WriteFile(filepath.Join(dir, "procs.4000000"), rec, 0o600); err != nil {
		t.Fatal(err)
	}
	return cmd, pgid
}

func TestSweepOrphansKillsMatchingGroup(t *testing.T) {
	dir := t.TempDir()
	cmd, _ := startGrouped(t, dir, "sleep") // binary base matches the process

	agent.SweepOrphans(dir)

	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("orphaned process group was not killed")
	}
}

func TestSweepOrphansIgnoresUnknownBinary(t *testing.T) {
	dir := t.TempDir()
	cmd, pgid := startGrouped(t, dir, "/usr/bin/some-other-tool")

	agent.SweepOrphans(dir)

	time.Sleep(200 * time.Millisecond)
	if err := syscall.Kill(pgid, 0); err != nil {
		t.Fatal("a process whose command does not match the record must not be killed")
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	_ = cmd.Wait()
}

// TestSweepOrphansKillsDetachedDescendant verifies a background process the CLI
// started outside its process group is swept too. A CLI that runs a command with
// an ampersand, nohup or setsid moves it to a new group, where killing the
// recorded group cannot reach it — and those are the processes that leak a port
// across restarts.
func TestSweepOrphansKillsDetachedDescendant(t *testing.T) {
	dir := t.TempDir()

	// The CLI: a shell that starts a detached sleep and then stays alive, so the
	// descendant is linked to it when the sweep runs.
	cmd := exec.Command("sh", "-c", "setsid sleep 30 & sleep 30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot spawn sh: %v", err)
	}

	pgid := cmd.Process.Pid

	rec, err := json.Marshal(map[int]string{pgid: "sh"})
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "procs.4000000"), rec, 0o600); err != nil {
		t.Fatal(err)
	}

	// Find the detached grandchild: it is not in the parent's process group.
	var orphan int

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, pid := range procChildren(t, pgid) {
			if !inGroup(t, pid, pgid) {
				orphan = pid
			}
		}

		if orphan != 0 {
			break
		}

		time.Sleep(20 * time.Millisecond)
	}

	if orphan == 0 {
		t.Skip("setsid did not produce a detached child on this system")
	}

	agent.SweepOrphans(dir)

	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the CLI process group was not killed")
	}

	// A killed process can linger as a zombie until it is reaped, and a zombie
	// still answers kill(pid, 0), so liveness is read from its state instead.
	if state := procState(t, orphan); state != "" && state != "Z" {
		_ = syscall.Kill(orphan, syscall.SIGKILL)

		t.Fatalf("the detached descendant survived the sweep (state %q)", state)
	}
}

// TestKillAllStopsGroupsAndDetachedDescendants verifies the clean-shutdown path
// terminates the CLI's group and the background process it detached, without
// waiting for the CLI to notice its parent is gone.
func TestKillAllStopsGroupsAndDetachedDescendants(t *testing.T) {
	dir := t.TempDir()

	rt := agent.NewRuntime(dir, "", false)

	cmd := exec.Command("sh", "-c", "setsid sleep 30 & sleep 30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot spawn sh: %v", err)
	}

	pgid := cmd.Process.Pid

	// Register the group exactly as the runner does.
	rt.Procs.Add(pgid, "sh")

	deadline := time.Now().Add(2 * time.Second)

	var detached int

	for time.Now().Before(deadline) {
		for _, pid := range procChildren(t, pgid) {
			if !inGroup(t, pid, pgid) {
				detached = pid
			}
		}

		if detached != 0 {
			break
		}

		time.Sleep(20 * time.Millisecond)
	}

	if detached == 0 {
		t.Skip("setsid did not produce a detached child on this system")
	}

	if err := rt.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// The detached child is a direct child of this process once Harbor adopts it,
	// so it has to be reaped here before its state can be read.
	done := make(chan struct{})
	go func() { _, _ = syscall.Wait4(detached, nil, 0, nil); close(done) }()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the CLI process group was not stopped on shutdown")
	}

	if state := procState(t, detached); state != "" && state != "Z" {
		_ = syscall.Kill(detached, syscall.SIGKILL)

		t.Fatalf("the detached descendant survived shutdown (state %q)", state)
	}
}

// TestKillAllWithNoProcesses verifies a runtime with nothing running is a no-op.
func TestKillAllWithNoProcesses(t *testing.T) {
	rt := agent.NewRuntime(t.TempDir(), "", false)

	if err := rt.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// procState returns a process's state letter, or "" when it is gone.
func procState(t *testing.T, pid int) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return ""
	}

	close := strings.LastIndexByte(string(data), ')')
	if close < 0 {
		return ""
	}

	fields := strings.Fields(string(data[close+1:]))
	if len(fields) == 0 {
		return ""
	}

	return fields[0]
}

// procChildren returns the live children of pid.
func procChildren(t *testing.T, pid int) []int {
	t.Helper()

	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}

	var out []int

	for _, e := range entries {
		child, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}

		data, err := os.ReadFile(filepath.Join("/proc", e.Name(), "stat"))
		if err != nil {
			continue
		}

		// Fields after the parenthesized command name: state, ppid, pgrp.
		close := strings.LastIndexByte(string(data), ')')
		if close < 0 {
			continue
		}

		fields := strings.Fields(string(data[close+1:]))
		if len(fields) < 3 {
			continue
		}

		if ppid, err := strconv.Atoi(fields[1]); err == nil && ppid == pid {
			out = append(out, child)
		}
	}

	return out
}

// inGroup reports whether pid belongs to process group pgid.
func inGroup(t *testing.T, pid, pgid int) bool {
	t.Helper()

	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return false
	}

	close := strings.LastIndexByte(string(data), ')')
	if close < 0 {
		return false
	}

	fields := strings.Fields(string(data[close+1:]))
	if len(fields) < 3 {
		return false
	}

	group, err := strconv.Atoi(fields[2])

	return err == nil && group == pgid
}

func TestSweepOrphansSkipsLiveOwner(t *testing.T) {
	dir := t.TempDir()
	cmd, pgid := startGrouped(t, dir, "sleep")
	// Rewrite the record under the still-running test process's PID.
	rec, _ := json.Marshal(map[int]string{pgid: "sleep"})
	name := "procs." + strconv.Itoa(os.Getpid())
	if err := os.WriteFile(filepath.Join(dir, name), rec, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(dir, "procs.4000000"))

	agent.SweepOrphans(dir)

	time.Sleep(200 * time.Millisecond)
	if err := syscall.Kill(pgid, 0); err != nil {
		t.Fatal("must not kill a child of a still-running instance")
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	_ = cmd.Wait()
}
