package aws

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
)

var checkAWSSSMDependencies = verifyAWSSSMDependencies

// Older clients/plugins pass the StartSession response (including TokenValue)
// on argv. These versions use an environment variable for that handoff.
func verifyAWSSSMDependencies(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	runner := core.RuntimeForProviderOperation(io.Discard).Exec
	for _, tool := range []struct {
		name, prefix, minimum, message string
	}{
		{"aws", "aws-cli/", "2.27.0", "AWS SSM SSH transport requires AWS CLI v2 >= 2.27.0 in PATH"},
		{"session-manager-plugin", "", "1.2.764.0", "AWS SSM SSH transport requires the Session Manager plugin >= 1.2.764.0 in PATH"},
	} {
		failure := core.NewSSHReadinessTerminalError(tool.message)
		if err := ctx.Err(); err != nil {
			return errors.Join(failure, err)
		}
		path, err := exec.LookPath(tool.name)
		if err != nil {
			return failure
		}
		result, err := runner.Run(ctx, core.LocalCommandRequest{
			Name: path, Args: []string{"--version"},
			MaxCapturedOutputBytes: 4096, CancelGracePeriod: 250 * time.Millisecond,
		})
		if err != nil || result.ExitCode != 0 {
			return errors.Join(failure, ctx.Err())
		}
		fields := strings.Fields(result.Stdout + " " + result.Stderr)
		if len(fields) == 0 || !strings.HasPrefix(fields[0], tool.prefix) {
			return failure
		}
		version := strings.TrimPrefix(fields[0], tool.prefix)
		if tool.name == "session-manager-plugin" {
			// Match the AWS CLI's parser exactly: it removes whitespace from
			// all stdout, and falls back to argv for an unparseable version.
			version = strings.Join(strings.Fields(result.Stdout), "")
		}
		if tool.name == "aws" && !strings.HasPrefix(version, "2.") || !awsSSMVersionAtLeast(version, tool.minimum) {
			return failure
		}
	}
	return nil
}

func awsSSMVersionAtLeast(version, minimum string) bool {
	parts, floor := strings.Split(version, "."), strings.Split(minimum, ".")
	if len(parts) != len(floor) {
		return false
	}
	comparison := 0
	for i, part := range parts {
		if part == "" || strings.Trim(part, "0123456789") != "" {
			return false
		}
		value, err := strconv.Atoi(part)
		if err != nil {
			return false
		}
		minValue, _ := strconv.Atoi(floor[i])
		if comparison == 0 {
			if value < minValue {
				comparison = -1
			} else if value > minValue {
				comparison = 1
			}
		}
	}
	return comparison >= 0
}
