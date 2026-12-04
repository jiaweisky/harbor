//go:build !linux && !windows

package agent

import "syscall"

// becomeSubreaper is a no-op: the child-subreaper attribute is a Linux facility
// and has no equivalent here. Descendants that detach still leave this process's
// tree, so the explicit descendant walk at kill time is what covers them.
func becomeSubreaper() error { return nil }

// reapOrphans reaps every exited child of this process, so a detached process
// that was killed does not linger as a zombie.
func reapOrphans() {
	for {
		var status syscall.WaitStatus

		pid, err := syscall.Wait4(-1, &status, syscall.WNOHANG, nil)
		if pid <= 0 || err != nil {
			return
		}
	}
}
