//go:build unix

package tool

import (
	"os/exec"
	"syscall"
)

// setPgroup puts the command in its own process group so abort/timeout can
// kill the whole tree (see BashTool.Run).
func setPgroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killTree kills the command's entire process group, including backgrounded
// descendants that inherited the stdout pipe.
func killTree(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

// SetPgroup is the exported form used by other packages that spawn external
// agent processes (the claude CLI backend).
func SetPgroup(cmd *exec.Cmd) { setPgroup(cmd) }

// KillTree is the exported form of killTree (see above).
func KillTree(cmd *exec.Cmd) { killTree(cmd) }
