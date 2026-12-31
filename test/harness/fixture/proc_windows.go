package fixture

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// ownGroup starts dfs in a process group of its own, so a stop reaches dfs
// alone, and a console's Ctrl+C reaches dt, which then stops it.
func ownGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
}

// stopGroup sends dfs's group a Ctrl+Break, which reaches a Go program as
// an interrupt, or ends dfs when kill is set. Without a console of dt's own
// there is nothing to send it through, and dfs is ended too.
func stopGroup(cmd *exec.Cmd, kill bool) {
	if !kill && windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(cmd.Process.Pid)) == nil {
		return
	}
	_ = cmd.Process.Kill()
}

// sameDevice reports whether a and b are on one device, which is not read
// on this platform: false.
func sameDevice(_, _ string) bool { return false }
