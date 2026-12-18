//go:build !windows

package uploader

import "os/exec"

func configureDetachedProcess(_ *exec.Cmd) {}
