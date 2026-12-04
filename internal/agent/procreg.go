package agent

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// procFilePrefix names the per-instance record of live CLI process groups. The
// suffix is the Harbor PID, so a startup can tell its own live siblings (which
// must be left alone) from records left by crashed instances.
const procFilePrefix = "procs."

// ProcRegistry records the process groups of running CLIs so that a crash does
// not leave orphans behind: a later startup reads the record and kills any
// group still alive.
type ProcRegistry struct {
	path string
	mu   sync.Mutex
	live map[int]string // pgid -> resolved binary path
}

// newProcRegistry starts an empty registry at path. Any stale record under the
// same name is overwritten: records of crashed instances are handled by
// SweepOrphans, and this registry tracks only this process's children.
func newProcRegistry(path string) *ProcRegistry {
	r := &ProcRegistry{path: path, live: map[int]string{}}

	r.mu.Lock()
	r.persistLocked()
	r.mu.Unlock()

	return r
}

// Add records a process group and its binary.
func (r *ProcRegistry) Add(pgid int, binary string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.live[pgid] = binary
	r.persistLocked()
}

// Remove forgets a process group.
func (r *ProcRegistry) Remove(pgid int) {
	r.mu.Lock()
	defer r.mu.Unlock()

	delete(r.live, pgid)
	r.persistLocked()
}

// Groups returns a snapshot of this instance's live process groups, so a
// shutdown can terminate them explicitly instead of relying on each CLI to
// notice that its parent went away.
func (r *ProcRegistry) Groups() []int {
	if r == nil {
		return nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	groups := make([]int, 0, len(r.live))
	for pgid := range r.live {
		groups = append(groups, pgid)
	}

	return groups
}

// KillAll terminates every live process group of this instance: SIGTERM first so
// a CLI can flush and exit, then SIGKILL for anything still standing after the
// grace period. It is the shutdown counterpart of SweepOrphans, which handles a
// previous instance that never got to run it.
//
// A group's descendants are terminated with it even when they changed process
// group, because the sweep walks the descendant tree rather than trusting the
// group alone.
func (r *ProcRegistry) KillAll(grace time.Duration) {
	// Every child of this process that is not a tracked group is a leftover from a
	// CLI: a background process it detached, adopted here because Harbor is the
	// subreaper. Collected first, killed after the group grace period below.
	adopted := adoptedChildren()

	groups := r.Groups()

	// The descendant lists are collected before anything is killed: killing the
	// parent reparents its children, which erases the links the walk depends on.
	descendants := make([][]int, len(groups))
	for i, pgid := range groups {
		descendants[i] = descendantPIDs(pgid)
	}

	if len(groups) == 0 {
		for _, pid := range adopted {
			killDescendant(pid, "")
		}

		reapOrphans()

		return
	}

	for _, pgid := range groups {
		terminateProcGroup(pgid)
	}

	deadline := time.Now().Add(grace)
	for i, pgid := range groups {
		for time.Now().Before(deadline) && processAlive(pgid) {
			time.Sleep(50 * time.Millisecond)
		}

		if processAlive(pgid) {
			slog.Warn("forcing a CLI process group to stop", "pgid", pgid)
		}

		killProcGroup(pgid)

		// A background process the CLI started with an ampersand, nohup or
		// setsid left the group, so the group kill cannot reach it.
		for _, pid := range descendants[i] {
			killDescendant(pid, "")
		}
	}

	for _, pid := range adopted {
		killDescendant(pid, "")
	}

	reapOrphans()
}

// persistLocked writes the record atomically. It is called with the lock held.
func (r *ProcRegistry) persistLocked() {
	if err := os.MkdirAll(filepath.Dir(r.path), 0o755); err != nil {
		return
	}

	b, err := json.Marshal(r.live)
	if err != nil {
		return
	}

	tmp := r.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return
	}

	_ = os.Rename(tmp, r.path)
}

// NewProcRegistry starts an empty registry for this process under dir. Records
// of live siblings are left alone; records from crashed instances are handled by
// SweepOrphans. A nil ProcRegistry is returned when dir is empty, disabling
// orphan tracking.
func NewProcRegistry(dir string) *ProcRegistry {
	if dir == "" {
		return nil
	}

	return newProcRegistry(filepath.Join(dir, fmt.Sprintf("%s%d", procFilePrefix, os.Getpid())))
}

// foreignCLIs are the coding-agent CLIs Harbor runs. A descendant whose program
// is one of these is left alone: it belongs to another agent's turn, not to the
// tree being swept.
var foreignCLIs = map[string]bool{
	"opencode":  true,
	"codebuddy": true,
	"codex":     true,
	"claude":    true,
}

// isForeignCLI reports whether binary is another coding-agent CLI.
func isForeignCLI(binary string) bool { return foreignCLIs[binary] }

// SweepOrphans kills CLI process groups recorded by previous Harbor runs that
// are still alive (for example after a crash). Records whose owning Harbor
// process is still running are left alone, so concurrent instances do not kill
// each other's children. A group is killed only when its command line still
// matches the recorded binary, to guard against PID reuse.
func SweepOrphans(dir string) {
	paths, _ := filepath.Glob(filepath.Join(dir, procFilePrefix+"*"))
	for _, path := range paths {
		if strings.HasSuffix(path, ".tmp") || ownerAlive(path) {
			continue
		}
		sweepFile(path)
	}
}

// ownerAlive reports whether the Harbor process that wrote a record is still
// running.
func ownerAlive(path string) bool {
	pid, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(path), procFilePrefix))
	if err != nil {
		return false
	}

	return processAlive(pid)
}

// sweepFile kills the still-matching groups in one record and removes it.
func sweepFile(path string) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}

	var live map[int]string
	if json.Unmarshal(b, &live) != nil {
		_ = os.Remove(path)
		return
	}

	// A background process the CLI detached is adopted by nobody now that its
	// parent is gone, so the parent links in this record no longer reach it.
	// Recording the adopted children of the dead owner is not possible across
	// processes; what remains is the group itself and any descendant still linked
	// to it, which the walk below collects.
	for pgid, binary := range live {
		if pgid <= 0 {
			continue
		}

		// Collected before anything is killed: killing the parent reparents its
		// children, which erases the parent links the walk depends on.
		descendants := descendantPIDs(pgid)

		if processMatches(pgid, binary) {
			killProcGroup(pgid)
			slog.Warn("killed orphaned CLI process group", "pgid", pgid, "binary", binary)
		}

		// A CLI that started a background process with an ampersand, nohup or
		// setsid moved it out of the group, where killing the group cannot reach
		// it. Those are the processes that leak a port or a lock across restarts.
		for _, pid := range descendants {
			if killDescendant(pid, binary) {
				slog.Warn("killed orphaned CLI descendant", "pid", pid, "binary", binary)
			}
		}
	}

	_ = os.Remove(path)
}
