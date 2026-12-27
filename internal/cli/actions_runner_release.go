package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

type actionsRunnerRelease struct {
	version string
	arch    string
	archive string
	digest  string
}

var runnerVersionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+([-+][0-9A-Za-z.+-]+)?$`)
var runnerDigestPattern = regexp.MustCompile(`^sha256:[0-9a-fA-F]{64}$`)
var runnerReleaseHTTPStatus = regexp.MustCompile(`\bHTTP [45][0-9]{2}\b`)

func resolveActionsRunnerRelease(ctx context.Context, target SSHTarget, version, machine string) (actionsRunnerRelease, error) {
	arch, err := NormalizeArchitecture(machine)
	if err != nil || strings.TrimSpace(machine) == "" {
		return actionsRunnerRelease{}, Exit(7, "unsupported Actions runner architecture")
	}
	if arch == ArchitectureAMD64 {
		arch = "x64"
	}
	endpoint := "repos/actions/runner/releases/latest"
	if version != "" && version != "latest" {
		if !runnerVersionPattern.MatchString(version) {
			return actionsRunnerRelease{}, Exit(2, "expected an Actions runner version or latest")
		}
		endpoint = "repos/actions/runner/releases/tags/v" + version
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	data, err := ghOutputWithChildEnvironment(ctx, "", target.ChildEnvDenylist, "api", "--hostname", "github.com", endpoint)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return actionsRunnerRelease{}, Exit(5, "GitHub Actions runner release metadata timed out")
		}
		if ctx.Err() != nil {
			return actionsRunnerRelease{}, context.Cause(ctx)
		}
		return actionsRunnerRelease{}, runnerReleaseLookupError(version, err)
	}
	return selectActionsRunnerRelease(data, version, arch, isWindowsNativeTarget(target))
}

func runnerReleaseLookupError(version string, err error) error {
	switch status := runnerReleaseHTTPStatus.FindString(err.Error()); status {
	case "HTTP 404":
		if version != "" && version != "latest" {
			return Exit(7, "GitHub Actions runner release v%s not found (HTTP 404). Check the requested version against actions/runner releases.", version)
		}
		return Exit(7, "No latest GitHub Actions runner release found (HTTP 404). Check published releases in actions/runner.")
	case "HTTP 401":
		return Exit(7, "GitHub Actions runner release lookup failed (HTTP 401). Run gh auth status --hostname github.com on the machine running Crabbox.")
	case "HTTP 403":
		return Exit(7, "GitHub Actions runner release lookup failed (HTTP 403). Check actions/runner access and API rate limits on the machine running Crabbox.")
	case "HTTP 429":
		return Exit(7, "GitHub Actions runner release lookup failed (HTTP 429). Retry after the API rate limit resets.")
	case "":
		return Exit(7, "Could not read GitHub Actions runner release metadata. Check GitHub connectivity and gh auth status on the machine running Crabbox.")
	default:
		return Exit(7, "GitHub Actions runner release lookup failed (%s). Check GitHub service status and access to actions/runner.", status)
	}
}

func selectActionsRunnerRelease(data, requested, arch string, windows bool) (actionsRunnerRelease, error) {
	var release struct {
		Tag    string `json:"tag_name"`
		Assets []struct{ Name, Digest string }
	}
	if err := json.Unmarshal([]byte(data), &release); err != nil {
		return actionsRunnerRelease{}, Exit(7, "invalid GitHub Actions runner release metadata")
	}
	version := strings.TrimPrefix(release.Tag, "v")
	if !runnerVersionPattern.MatchString(version) || requested != "" && requested != "latest" && version != requested {
		return actionsRunnerRelease{}, Exit(7, "unexpected GitHub Actions runner release version")
	}
	platform, suffix := "linux", "tar.gz"
	if windows {
		platform, suffix = "win", "zip"
	}
	archive := fmt.Sprintf("actions-runner-%s-%s-%s.%s", platform, arch, version, suffix)
	var digest string
	for _, asset := range release.Assets {
		if asset.Name != archive {
			continue
		}
		if digest != "" || !runnerDigestPattern.MatchString(asset.Digest) {
			return actionsRunnerRelease{}, Exit(7, "expected one SHA-256 digest for %s", archive)
		}
		digest = strings.ToLower(strings.TrimPrefix(asset.Digest, "sha256:"))
	}
	if digest == "" {
		return actionsRunnerRelease{}, Exit(7, "GitHub Actions runner release has no %s", archive)
	}
	return actionsRunnerRelease{version: version, arch: arch, archive: archive, digest: digest}, nil
}
