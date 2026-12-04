//go:build !windows

package agent

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func terminateGroup(p *Process) {
	if p.pgid > 0 {
		_ = syscall.Kill(-p.pgid, syscall.SIGTERM)
	}
}

// terminateProcGroup sends SIGTERM to a process group.
func terminateProcGroup(pgid int) {
	if pgid > 0 {
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
	}
}

// pids reads every live pid on the system. /proc is authoritative here and
// cheaper than shelling out to ps.
func pids() []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}

	out := make([]int, 0, len(entries))

	for _, e := range entries {
		if pid, err := strconv.Atoi(e.Name()); err == nil {
			out = append(out, pid)
		}
	}

	return out
}

// parentOf reports pid's parent pid. A process that has already exited, or one
// whose record cannot be read, reports false.
func parentOf(pid int) (int, bool) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, false
	}

	// The command name is parenthesized and may contain spaces and parentheses,
	// so split after the last ')': the fields that follow are state then ppid.
	close := bytes.LastIndexByte(data, ')')
	if close < 0 || close+2 >= len(data) {
		return 0, false
	}

	fields := bytes.Fields(data[close+2:])
	if len(fields) < 2 {
		return 0, false
	}

	ppid, err := strconv.Atoi(string(fields[1]))
	if err != nil {
		return 0, false
	}

	return ppid, true
}

// descendantPIDs returns every live descendant of pid, breadth first.
//
// The walk is by parent link, not by process group: a CLI that starts a
// background process with an ampersand, nohup or setsid moves it to a new
// group, and those are exactly the processes that outlive the CLI. It must run
// before the parent is killed, because killing reparents them and erases the
// relationship.
func descendantPIDs(pid int) []int {
	children := map[int][]int{}

	for _, candidate := range pids() {
		if ppid, ok := parentOf(candidate); ok {
			children[ppid] = append(children[ppid], candidate)
		}
	}

	var out []int

	queue := []int{pid}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		next := children[current]
		queue = append(queue, next...)
		out = append(out, next...)
	}

	return out
}

// killDescendant terminates one descendant of a CLI.
//
// A background process the CLI spawned usually has no relation to the CLI's
// binary name: a sleep started by an agent is a sleep, not an opencode. So this
// kills anything in the CLI's descendant tree except another known CLI, which is
// the one case where killing would take out a different agent's work.
func killDescendant(pid int, binary string) bool {
	if pid <= 0 || pid == os.Getpid() {
		return false
	}

	if processMatches(pid, binary) {
		_ = syscall.Kill(pid, syscall.SIGKILL)

		return true
	}

	cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil || len(cmdline) == 0 {
		return false
	}

	argv0, _, _ := bytes.Cut(cmdline, []byte{0})
	if len(argv0) == 0 {
		return false
	}

	if isForeignCLI(filepath.Base(string(argv0))) {
		return false
	}

	_ = syscall.Kill(pid, syscall.SIGKILL)

	return true
}

func killGroup(p *Process) {
	if p.pgid > 0 {
		_ = syscall.Kill(-p.pgid, syscall.SIGKILL)
	}
}

// becomeSubreaper makes this process the reaper for its whole descendant tree.
//
// Without it, a background process a CLI detached is reparented to init the
// moment its own parent exits, and the link to Harbor is gone: no walk can find
// it, so it survives every shutdown and holds its ports and files. As a
// subreaper, Harbor receives those orphans instead, which keeps them in its tree
// where descendantPIDs can still see them.
func becomeSubreaper() error {
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("PR_SET_CHILD_SUBREAPER: %w", err)
	}

	return nil
}

// reapOrphans reaps every exited child of this process, so the processes adopted
// as a subreaper do not linger as zombies.
func reapOrphans() {
	for {
		var status syscall.WaitStatus

		pid, err := syscall.Wait4(-1, &status, syscall.WNOHANG, nil)
		if pid <= 0 || err != nil {
			return
		}
	}
}

// adoptedChildren returns this process's live child pids that are not tracked
// process groups. As a subreaper Harbor adopts every orphan in its tree, so these
// are the background processes a CLI left behind.
func adoptedChildren() []int {
	self := os.Getpid()

	var out []int

	for _, pid := range pids() {
		if ppid, ok := parentOf(pid); ok && ppid == self {
			out = append(out, pid)
		}
	}

	return out
}

// killProcGroup sends SIGKILL to a process group.
func killProcGroup(pgid int) {
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
}

// processAlive reports whether a process with pid exists (including a zombie).
func processAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

// processMatches reports whether pid's command line's program is binary. It is
// conservative: when the command line cannot be read it returns false, so a
// reused PID is never killed by mistake.
func processMatches(pid int, binary string) bool {
	want := filepath.Base(binary)

	if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid)); err == nil {
		argv0, _, _ := bytes.Cut(data, []byte{0})

		return len(argv0) > 0 && filepath.Base(string(argv0)) == want
	}

	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "command=").Output()
	if err != nil {
		return false
	}

	fields := strings.Fields(strings.TrimSpace(string(out)))

	return len(fields) > 0 && filepath.Base(fields[0]) == want
}
