//go:build !windows

package cli

import (
	"io"
	"os/exec"
)

func runCommandWithPlatformStreams(cmd *exec.Cmd, stdout, stderr io.Writer, beforeStart ...func() error) error {
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if len(beforeStart) > 0 && beforeStart[0] != nil {
		if err := beforeStart[0](); err != nil {
			return err
		}
	}
	return cmd.Run()
}
