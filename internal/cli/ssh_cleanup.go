package cli

import (
	"context"
	"errors"
	"io"
)

type cleanupSSHFailure string

func (e cleanupSSHFailure) Error() string { return "SSH exit status 255 (" + string(e) + ")" }

// Guest cleanup is best effort. Keep only fixed diagnostic categories, never
// SSH output, which may include provider credentials or remote command text.
// Even a remote program can exit 255, so leave unrecognized failures ambiguous.
func newCleanupDiagnostic() *sshReadinessDiagnostic {
	return newSSHReadinessDiagnostic(SSHTarget{ReadinessErrorPatterns: []SSHReadinessErrorPattern{
		{Fragment: "REMOTE HOST IDENTIFICATION HAS CHANGED", Message: "host key changed"},
		{Fragment: "Permission denied (", Message: "authentication rejected"},
		{Fragment: "Too many authentication failures", Message: "authentication rejected"},
		{Fragment: "No more authentication methods to try", Message: "authentication rejected"},
		{Fragment: "Could not resolve hostname", Message: "name resolution failed"},
		{Fragment: "Connection timed out", Message: "connection timed out"},
		{Fragment: "Connection refused", Message: "connection refused"},
		{Fragment: "No route to host", Message: "host unreachable"},
		{Fragment: "Network is unreachable", Message: "network unreachable"},
		{Fragment: "Connection reset", Message: "connection reset"},
		{Fragment: "Connection closed", Message: "connection closed"},
	}})
}

func runGuestCleanupSSH(ctx context.Context, target SSHTarget, remote string) error {
	diagnostic := newCleanupDiagnostic()
	err := executeSSH(ctx, &target, remote, nil, 0, 0, "10", "3", io.Discard, diagnostic)
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if exitCode(err) != 255 {
		return err
	}
	reason := "cause unknown"
	if diagnostic.hostKeyRejected() || errors.Is(err, errSSHHostKeyVerification) {
		reason = "host key verification failed"
	} else if match := diagnostic.terminalError(); match != nil {
		reason = match.Error()
	}
	return cleanupSSHFailure(reason)
}
