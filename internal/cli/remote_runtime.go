package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/openclaw/crabbox/internal/remoteruntime"
	"github.com/openclaw/crabbox/internal/runtimeartifact"
)

// An explicit operator artifact set supports unpublished and offline builds.
// Without one, existing shell-backed installations retain their current route.
const runtimeArtifactsEnv = "CRABBOX_RUNTIME_ARTIFACTS"

type nativeRuntimeContextKey struct{}

type remoteNativeRuntime struct {
	target       SSHTarget
	nonce        string
	path         string
	shell        wslStageShell
	identity     runtimeartifact.Identity
	cachePin     bool
	conversation *nativeConversation
}

func (r *remoteNativeRuntime) command(args ...string) string {
	words := []string{r.path, remoteruntime.Command}
	words = append(words, args...)
	for i := range words {
		words[i] = shellQuote(words[i])
	}
	return remotePOSIXControlCommand("exec " + strings.Join(words, " "))
}

func (r *remoteNativeRuntime) runCommand(nonce string, commandBytes int, inputBytes int64, budget time.Duration, purpose, lifetime string) string {
	milliseconds := budget / time.Millisecond
	if budget%time.Millisecond != 0 {
		milliseconds++
	}
	return r.command("run", remoteruntime.Protocol, nonce, strconv.Itoa(commandBytes), strconv.FormatInt(inputBytes, 10),
		strconv.FormatInt(wslStageIdleTimeout.Milliseconds(), 10), strconv.FormatInt(wsl2SignalGrace.Milliseconds(), 10),
		strconv.FormatInt(int64(milliseconds), 10), purpose, lifetime)
}

func (r *remoteNativeRuntime) close(ctx context.Context) error {
	if r.conversation != nil {
		defer r.conversation.Close()
	}
	cleanupCtx, cancel := wslStageCleanupContext(ctx, 15*time.Second, 5*time.Second)
	defer cancel()
	var err error
	if isWindowsNativeTarget(r.target) {
		err = r.runWindows(cleanupCtx, windowsFilesystemRemoveScript(r), io.Discard)
	} else {
		script := nativeRuntimeRemovePathScript(r.path, r.nonce)
		if r.cachePin && r.path == "" {
			script = nativeRuntimeCacheRootScript + nativeRuntimeRemoveDirectoryScript(`"$cache/crabbox-runtime-`+r.nonce+`"`, r.nonce)
		}
		err = r.runPOSIX(cleanupCtx, script, io.Discard)
	}
	if err != nil {
		return fmt.Errorf("remote runtime staging cleanup unconfirmed for %s: %w", r.path, err)
	}
	return nil
}

func (r *remoteNativeRuntime) runPOSIX(ctx context.Context, script string, stdout io.Writer) error {
	command := remotePOSIXControlCommand(script)
	if r.conversation != nil && r.conversation.usable() {
		return r.conversation.call(ctx, command, nil, 0, false, stdout, io.Discard)
	}
	if isWindowsWSL2Target(r.target) {
		budget, err := nativeRuntimeTransportBudget(ctx)
		if err != nil {
			return err
		}
		command, err = nativeWSLPOSIXCommand(script, budget, r.shell)
		if err != nil {
			return err
		}
	}
	transport := sshTransportPreparation{command: command}
	return runNativeRuntimeSetup(ctx, &transport, r.target, stdout)
}

func (r *remoteNativeRuntime) runMetadata(ctx context.Context, args []string, stdout io.Writer) error {
	command := r.command(args...)
	if isWindowsWSL2Target(r.target) {
		budget, err := nativeRuntimeTransportBudget(ctx)
		if err != nil {
			return err
		}
		command, err = nativeWSLMetadataCommand(r.path, append([]string{remoteruntime.Command}, args...), min(time.Minute, budget), r.shell)
		if err != nil {
			return err
		}
	}
	transport := sshTransportPreparation{command: command}
	return runNativeRuntimeSetup(ctx, &transport, r.target, stdout)
}

func runNativeRuntimeSetup(ctx context.Context, transport *sshTransportPreparation, target SSHTarget, stdout io.Writer) error {
	profile := sshReadinessProfileForTarget(target)
	diagnostic := newSynchronizedBuffer(4096)
	// Match readiness without replaying commands after an ambiguous disconnect:
	// installation and cache publication may already have changed remote state.
	_, err := transport.runOnce(ctx, target, profile.connectTimeout, profile.connectionAttempts, stdout, &diagnostic, false)
	if err == nil {
		return nil
	}
	detail, truncated := diagnostic.boundedString()
	if truncated {
		// Drop the partial last line before redaction so a cut-off credential
		// cannot escape exact-value matching.
		detail = detail[:strings.LastIndex(detail, "\n")+1] + "[SSH diagnostics truncated]"
	}
	detail = strings.TrimSpace(redactSSHTransportDiagnostic(target, detail))
	if detail != "" {
		return fmt.Errorf("%w; SSH: %s", err, detail)
	}
	return err
}

func (r *remoteNativeRuntime) confirmCleanup(ctx context.Context, nonce string) error {
	budget, err := nativeRuntimeTransportBudget(ctx)
	if err != nil {
		return err
	}
	millis := min(budget, remoteruntime.MaxCleanupWait).Milliseconds()
	return r.runMetadata(ctx, []string{"control", remoteruntime.Protocol, nonce, "cleanup", strconv.FormatInt(millis, 10)}, io.Discard)
}

func nativeRuntimeTransportBudget(ctx context.Context) (time.Duration, error) {
	if err := context.Cause(ctx); err != nil {
		return 0, err
	}
	budget := sshTransportPreparationTimeout
	if deadline, ok := ctx.Deadline(); ok {
		budget = time.Until(deadline)
	}
	if budget < time.Millisecond {
		return 0, context.DeadlineExceeded
	}
	return budget, nil
}

func prepareNativeRuntime(ctx context.Context, target SSHTarget, artifacts runtimeartifact.Source) (installed *remoteNativeRuntime, err error) {
	return preparePOSIXRuntime(ctx, target, artifacts, runtimeartifact.Requirement{Capability: runtimeartifact.Supervisor, ProtocolVersion: remoteruntime.Protocol})
}

// preparePOSIXRuntime owns one temporary executable, regardless of capability.
// Filesystem identity is checked by the first framed response, not a supervisor hello.
func preparePOSIXRuntime(ctx context.Context, target SSHTarget, artifacts runtimeartifact.Source, required runtimeartifact.Requirement) (installed *remoteNativeRuntime, err error) {
	var remote *remoteNativeRuntime
	defer func() {
		if err != nil && remote != nil {
			err = errors.Join(err, remote.close(ctx))
			installed = nil
		}
	}()
	artifactOS, err := posixRuntimeOS(target, required)
	if err != nil {
		return nil, err
	}
	if artifacts == nil {
		return nil, errors.New("runtime artifact source is unavailable")
	}
	probeCtx, cancelProbe := context.WithTimeout(ctx, sshTransportPreparationTimeout)
	defer cancelProbe()
	runtime := &remoteNativeRuntime{target: target}
	defer func() {
		requested, _ := ctx.Value(nativeConversationRequestedKey{}).(bool)
		if err == nil && installed != nil && requested && target.TargetOS == targetLinux {
			if installed.conversation == nil {
				installed.conversation, err = startNativeConversation(probeCtx, installed, installed.command("conversation"))
			}
			if err != nil {
				err = errors.Join(err, installed.close(ctx))
				installed = nil
			}
		}
	}()
	if isWindowsWSL2Target(target) {
		runtime.shell, err = discoverNativeWSLShell(probeCtx, target)
		if err != nil {
			return nil, err
		}
	}
	cache := target.TargetOS == targetLinux && required.Capability == runtimeartifact.Supervisor
	nonce, err := randomHex(16)
	if err != nil {
		return nil, err
	}
	runtime.nonce = nonce
	var cachedArtifact *runtimeartifact.Artifact
	if cache {
		// This local hint never replaces the authenticated architecture report.
		cachedArtifact, _ = artifacts.Open(ctx, runtimeartifact.Target{OS: artifactOS, Arch: "amd64"})
		if cachedArtifact != nil {
			defer func() { err = errors.Join(err, cachedArtifact.Close()) }()
			runtime.identity = cachedArtifact.Identity()
			if runtime.identity.Target != (runtimeartifact.Target{OS: artifactOS, Arch: "amd64"}) || runtime.identity.Capability != required.Capability || runtime.identity.ProtocolVersion != required.ProtocolVersion || runtime.identity.BuildID != required.BuildID {
				return nil, errors.New("runtime source does not fulfill the requested capability identity")
			}
		}
	}
	requested, _ := ctx.Value(nativeConversationRequestedKey{}).(bool)
	if requested && cachedArtifact != nil {
		runtime.cachePin = true
		remote = runtime
		script := nativeRuntimeCacheRootScript + "[ \"$(uname -m)\" = x86_64 ] || exit 80\n" + nativeRuntimeCacheProbeBody(runtime, `"$cache/crabbox-runtime-`+nonce+`"`)
		script = strings.Replace(script, "printf 'CBX-CACHE-MISS\\n'; exit 0", "exit 80", 1)
		script = strings.Replace(script, `"$directory/crabbox" `+shellQuote(remoteruntime.Command)+` identity`, `exec "$directory/crabbox" `+shellQuote(remoteruntime.Command)+` conversation`, 1)
		runtime.conversation, err = startNativeConversation(probeCtx, runtime, remotePOSIXControlCommand(script))
		if err == nil {
			return runtime, nil
		}
		// No user command or owner request has been sent. A cache miss alone
		// permits ordinary artifact installation; transport/identity failures fail closed.
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 80 {
			return nil, err
		}
		err = nil
	}
	discovery := "uname -m\nif command -v gzip >/dev/null 2>&1; then printf 'gzip\\n'; else printf 'raw\\n'; fi"
	if cache {
		discovery += "\n" + nativeRuntimeCacheRootScript + "printf '%s\\n' \"$cache\"\n"
	}
	if cachedArtifact != nil {
		discovery = nativeRuntimeCacheDiscoveryScript(runtime)
		runtime.cachePin = true
		remote = runtime
	}
	architecture := newSynchronizedBuffer(16385)
	if err := runtime.runPOSIX(probeCtx, discovery, &architecture); err != nil {
		return nil, fmt.Errorf("discover native runtime architecture: %w", err)
	}
	arch := ""
	parts := 3
	if cachedArtifact != nil {
		parts = 4
	}
	report := strings.SplitN(strings.TrimSuffix(architecture.String(), "\n"), "\n", parts)
	if cache && (len(report) != parts || !path.IsAbs(report[2]) || strings.ContainsAny(report[2], "\r\n")) {
		return nil, errors.New("invalid native runtime cache location")
	}
	if !cache && len(report) != 2 {
		return nil, errors.New("invalid native runtime capability report")
	}
	capabilities := strings.Fields(strings.Join(report[:min(2, len(report))], "\n"))
	if len(capabilities) != 2 || capabilities[1] != "gzip" && capabilities[1] != "raw" {
		return nil, errors.New("invalid native runtime capability report")
	}
	switch capabilities[0] {
	case "x86_64":
		arch = "amd64"
	case "aarch64", "arm64":
		arch = "arm64"
	default:
		return nil, errors.New("unsupported native runtime architecture")
	}
	artifact := cachedArtifact
	if artifact == nil || arch != "amd64" {
		artifact, err = artifacts.Open(ctx, runtimeartifact.Target{OS: artifactOS, Arch: arch})
		if artifact != nil {
			defer func() { err = errors.Join(err, artifact.Close()) }()
		}
	}
	if err != nil {
		return nil, err
	}
	if artifact == nil {
		return nil, errors.New("runtime source returned no artifact")
	}
	identity := artifact.Identity()
	if identity.Target != (runtimeartifact.Target{OS: artifactOS, Arch: arch}) || identity.Capability != required.Capability || identity.ProtocolVersion != required.ProtocolVersion || identity.BuildID != required.BuildID {
		return nil, errors.New("runtime source does not fulfill the requested capability identity")
	}
	runtime.identity = identity
	runtime.nonce, runtime.path = nonce, "/tmp/crabbox-runtime-"+nonce+"/crabbox"
	if cache {
		runtime.path = path.Join(report[2], "crabbox-runtime-"+nonce, "crabbox")
		remote = runtime // A failed probe may still have created a private pin.
		if cachedArtifact != nil && arch == "amd64" {
			if report[3] != "CBX-CACHE-MISS" {
				if err := validateNativeRuntimeIdentity([]byte(report[3]), arch); err != nil {
					return nil, err
				}
				return runtime, nil
			}
		} else {
			hello := newSynchronizedBuffer(4097)
			if err := runtime.runPOSIX(probeCtx, nativeRuntimeCacheProbeScript(runtime), &hello); err != nil {
				return nil, fmt.Errorf("probe native runtime cache: %w", err)
			}
			if hello.String() != "CBX-CACHE-MISS\n" {
				if err := validateNativeRuntimeIdentity(hello.Bytes(), arch); err != nil {
					return nil, err
				}
				return runtime, nil
			}
		}
	}
	var payload io.ReadSeeker = artifact
	transportSize, compressed := identity.Size, false
	if capabilities[1] == "gzip" {
		compressionCtx, cancelCompression := context.WithTimeout(ctx, wslStageBudget(wslStageTimeout, wslStageIdleTimeout, identity.Size))
		packed, packErr := runtimeartifact.CompressGzip(compressionCtx, artifact)
		cancelCompression()
		if packErr != nil {
			return nil, fmt.Errorf("compress native runtime: %w", packErr)
		}
		defer func() { err = errors.Join(err, packed.Close()) }()
		if packed.Size() < identity.Size {
			payload, transportSize, compressed = packed, packed.Size(), true
		}
	}
	// Artifact installation has its own size-dependent allowance. It does not
	// consume the worker's execution clock or its separate cleanup reserve.
	transferBudget := wslStageBudget(wslStageTimeout, wslStageIdleTimeout, transportSize)
	// The checksum-tool-free path reads the full artifact back as well.
	readbackBudget := wslStageBudget(wslStageTimeout, wslStageIdleTimeout, identity.Size)
	installCtx, cancelInstall := context.WithTimeout(ctx, addWSLStageDurations(transferBudget, readbackBudget))
	defer cancelInstall()
	transport, input, err := runtime.prepareUpload(payload, transportSize, identity.Size, compressed, transferBudget)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, input.close()) }()
	remote = runtime // A failed dispatch may still have created remote staging.
	if err := runNativeRuntimeSetup(installCtx, &transport, target, io.Discard); err != nil {
		return nil, fmt.Errorf("upload native runtime: %w", err)
	}
	if err := verifyNativeRuntimeBytes(installCtx, runtime, identity); err != nil {
		return nil, err
	}
	if required.Capability == runtimeartifact.Filesystem {
		return runtime, nil
	}
	if required.Capability == runtimeartifact.Egress {
		hello := newSynchronizedBuffer(4097)
		if err := runtime.runPOSIX(installCtx, shellQuote(runtime.path)+" egress client "+egressIdentityArg, &hello); err != nil {
			return nil, fmt.Errorf("egress helper handshake: %w", err)
		}
		if err := validateEgressRuntimeIdentity(hello.Bytes(), arch); err != nil {
			return nil, err
		}
		return runtime, nil
	}
	hello := newSynchronizedBuffer(4097)
	if cache {
		handshake := runtime.command("identity") + " && " + remotePOSIXControlCommand(nativeRuntimeCachePublishScript(runtime))
		err = runtime.runPOSIX(installCtx, handshake, &hello)
	} else {
		err = runtime.runMetadata(installCtx, []string{"identity"}, &hello)
	}
	if err != nil {
		return nil, fmt.Errorf("native runtime handshake: %w", err)
	}
	if err := validateNativeRuntimeIdentity(hello.Bytes(), arch); err != nil {
		return nil, err
	}
	return runtime, nil
}

func (r *remoteNativeRuntime) prepareUpload(payload io.ReadSeeker, transportSize, executableSize int64, compressed bool, budget time.Duration) (sshTransportPreparation, *replayableSSHInput, error) {
	command := remotePOSIXControlCommand(nativeRuntimeUploadPathScript(r.path, r.nonce, transportSize, executableSize, compressed))
	var prefix []byte
	if isWindowsWSL2Target(r.target) {
		installer := nativeRuntimeUploadScript(r.nonce, transportSize, executableSize, compressed)
		var err error
		command, err = nativeWSLUploadCommand(installer, transportSize, budget, r.shell)
		if err != nil {
			return sshTransportPreparation{}, nil, err
		}
		prefix = []byte(installer)
	}
	input, err := newReplayableSSHInputStream(prefix, payload, transportSize)
	if err != nil {
		return sshTransportPreparation{}, nil, err
	}
	return sshTransportPreparation{command: command, replay: input}, input, nil
}

func nativeRuntimeUploadScript(nonce string, transportSize, executableSize int64, compressed bool) string {
	return nativeRuntimeUploadPathScript("/tmp/crabbox-runtime-"+nonce+"/crabbox", nonce, transportSize, executableSize, compressed)
}

func nativeRuntimeUploadPathScript(executable, nonce string, transportSize, executableSize int64, compressed bool) string {
	directory := shellQuote(path.Dir(executable))
	unpack := "mv -- \"$directory/upload.part\" \"$directory/crabbox.part\" || exit 74\n"
	if compressed {
		unpack = "gzip -dc -- \"$directory/upload.part\" >\"$directory/crabbox.part\" || exit 74\n" +
			"rm -f -- \"$directory/upload.part\" || exit 74\n"
	}
	return "set -eu\numask 077\ndirectory=" + directory + "\n" +
		"mkdir -m 700 -- \"$directory\" || exit 74\n" +
		"printf %s " + shellQuote(nonce) + " >\"$directory/.nonce\" || exit 74\n" +
		"head -c " + strconv.FormatInt(transportSize, 10) + " >\"$directory/upload.part\" || exit 74\n" +
		"[ \"$(wc -c <\"$directory/upload.part\")\" -eq " + strconv.FormatInt(transportSize, 10) + " ] || exit 74\n" + unpack +
		"[ \"$(wc -c <\"$directory/crabbox.part\")\" -eq " + strconv.FormatInt(executableSize, 10) + " ] || exit 74\n" +
		"chmod 500 \"$directory/crabbox.part\" || exit 74\n" +
		"mv -- \"$directory/crabbox.part\" \"$directory/crabbox\"\n"
}

func nativeRuntimeRemovePathScript(executable, nonce string) string {
	return nativeRuntimeRemoveDirectoryScript(shellQuote(path.Dir(executable)), nonce)
}

func nativeRuntimeRemoveDirectoryScript(directory, nonce string) string {
	return "set -eu\ndirectory=" + directory + "\n" +
		"if [ ! -e \"$directory\" ] && [ ! -L \"$directory\" ]; then exit 0; fi\n" +
		"[ -d \"$directory\" ] && [ ! -L \"$directory\" ] && [ -O \"$directory\" ] || exit 74\n" +
		"[ \"$(cat \"$directory/.nonce\")\" = " + shellQuote(nonce) + " ] || exit 74\n" +
		"rm -rf -- \"$directory\" || exit 74\n" +
		"[ ! -e \"$directory\" ] && [ ! -L \"$directory\" ]\n"
}

func verifyNativeRuntimeBytes(ctx context.Context, runtime *remoteNativeRuntime, identity runtimeartifact.Identity) error {
	path := shellQuote(runtime.path)
	command := "if command -v sha256sum >/dev/null 2>&1; then sha256sum -- " + path +
		"; elif command -v shasum >/dev/null 2>&1; then shasum -a 256 -- " + path +
		"; else printf 'CBX-NO-SHA256\\n'; fi"
	output := newSynchronizedBuffer(4097)
	if err := runtime.runPOSIX(ctx, command, &output); err != nil {
		return fmt.Errorf("verify native runtime bytes: %w", err)
	}
	if output.String() == "CBX-NO-SHA256\n" {
		// Minimal hosts need no new checksum utility: authenticated readback
		// verifies the exact staged bytes before any executable is started.
		writer := &runtimeDigestWriter{hash: sha256.New(), remaining: identity.Size}
		if err := runtime.runPOSIX(ctx, "exec cat -- "+path, writer); err != nil {
			return fmt.Errorf("read back native runtime: %w", err)
		}
		if writer.remaining != 0 || hex.EncodeToString(writer.hash.Sum(nil)) != identity.SHA256 {
			return errors.New("native runtime checksum mismatch")
		}
		return nil
	}
	filename, prefix := runtime.path, ""
	if strings.HasPrefix(output.String(), `\`) {
		prefix = `\`
		filename = strings.ReplaceAll(filename, `\`, `\\`)
	}
	if output.String() != prefix+identity.SHA256+"  "+filename+"\n" {
		return errors.New("native runtime checksum mismatch")
	}
	return nil
}

type runtimeDigestWriter struct {
	hash      hash.Hash
	remaining int64
}

func (w *runtimeDigestWriter) Write(data []byte) (int, error) {
	if int64(len(data)) > w.remaining {
		return 0, errors.New("native runtime readback exceeds artifact size")
	}
	n, err := w.hash.Write(data)
	w.remaining -= int64(n)
	return n, err
}

func validateNativeRuntimeIdentity(data []byte, arch string) error {
	var identity remoteruntime.Identity
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if len(data) > 4096 || decoder.Decode(&identity) != nil || identity.Protocol != remoteruntime.Protocol || identity.OS != "linux" || identity.Arch != arch || !identity.Runnable {
		return errors.New("native runtime identity mismatch")
	}
	if decoder.Decode(new(any)) != io.EOF {
		return errors.New("native runtime identity contains trailing output")
	}
	return nil
}

// Native Windows has a separate bootstrap; WSL always installs a Linux artifact.
func posixRuntimeOS(target SSHTarget, required runtimeartifact.Requirement) (string, error) {
	switch required.Capability {
	case runtimeartifact.Supervisor:
		if required.ProtocolVersion != remoteruntime.Protocol || required.BuildID != "" {
			return "", errors.New("invalid supervisor requirement")
		}
	case runtimeartifact.Filesystem:
		if required.ProtocolVersion != "1" || required.BuildID == "" {
			return "", errors.New("invalid filesystem requirement")
		}
	case runtimeartifact.Egress:
		if required.ProtocolVersion != runtimeartifact.EgressProtocol || required.BuildID != "" {
			return "", errors.New("invalid egress requirement")
		}
	default:
		return "", errors.New("unsupported runtime capability")
	}
	if target.TargetOS == targetLinux || isWindowsWSL2Target(target) {
		return "linux", nil
	}
	if target.TargetOS == targetMacOS && required.Capability == runtimeartifact.Filesystem {
		return "darwin", nil
	}
	return "", errors.New("runtime capability is unavailable for this POSIX target")
}
