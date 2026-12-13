package cli

import (
	"io"
	"os/exec"
)

func runSSHCommandWithLocalDiagnostics(cmd *exec.Cmd, stdout, stderr io.Writer, beforeStart ...func() error) (bool, error) {
	return false, runSSHCommand(cmd, stdout, stderr, beforeStart...)
}
