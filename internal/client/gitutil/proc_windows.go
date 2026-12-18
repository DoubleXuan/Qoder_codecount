//go:build windows

package gitutil

import (
	"os/exec"
	"syscall"
)

const createNoWindow = 0x08000000

func configureSubprocess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: createNoWindow,
		HideWindow:    true,
	}
}
