//go:build linux

package agent

import (
	"fmt"
	"syscall"

	"golang.org/x/sys/unix"
)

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
