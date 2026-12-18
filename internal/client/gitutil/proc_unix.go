//go:build !windows

package gitutil

import "os/exec"

func configureSubprocess(_ *exec.Cmd) {}
