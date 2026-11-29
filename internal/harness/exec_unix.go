// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package harness

import (
	"os/exec"
	"syscall"
)

// setGroupKill puts the harness in its own process group and makes a cancelled context kill the whole group, so a
// child that stays in the group cannot outlive the harness or hold its output open. A descendant that leaves the group
// (setsid, a double fork) is not reached: the boundary for those is sandbox or pod teardown (RUN-10).
func setGroupKill(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return nil
		}
		return err
	}
}

// killGroup kills what is left of the harness's process group once the harness has returned, for any reason, so a
// child it backgrounded in the group does not outlive the session (RUN-10). A descendant that left the group (setsid,
// a double fork) is not reached; sandbox or pod teardown is the boundary for those. It does nothing if the process
// never started.
func killGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // ESRCH: the group is already gone
}
