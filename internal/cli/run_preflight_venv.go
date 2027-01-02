package cli

import (
	"context"
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"github.com/openclaw/crabbox/internal/remoteruntime"
)

//go:embed scripts/functional-preflight-completion.sh
var functionalPreflightCompletionScript string

//go:embed scripts/functional-preflight-posix.sh
var functionalPreflightPOSIXTemplate string

//go:embed scripts/functional-preflight-wsl-control.ps1
var functionalPreflightWSLControlTemplate string

var runFunctionalPreflightControl = functionalPreflightControl

var runOwnedFunctionalPreflight = func(ctx context.Context, target SSHTarget, workdir string, env map[string]string, envFiles []string) (functionalPreflightCompletion, error) {
	if isWindowsNativeTarget(target) {
		return functionalPreflightCompletion{}, errors.New("functional preflight is unsupported on native Windows")
	}
	if isWindowsWSL2Target(target) {
		return runWSLFunctionalPreflight(ctx, target, workdir, env, envFiles)
	}
	return runPOSIXFunctionalPreflight(ctx, target, workdir, env, envFiles)
}

type functionalPreflightOwnerError struct {
	err   error
	cause error
}

func (e functionalPreflightOwnerError) Error() string                 { return e.err.Error() }
func (e functionalPreflightOwnerError) Unwrap() error                 { return e.err }
func (e functionalPreflightOwnerError) RunClassificationCause() error { return e.cause }

func functionalPreflightWithOwnerError(ctx context.Context, err error) error {
	if owner := workspaceOwnerFromContext(ctx); owner != nil {
		if ownerErr := owner.Err(); ownerErr != nil {
			// Renewal stores its error separately before canceling the plain
			// context. Keep that provenance through subsequent cleanup joins.
			return functionalPreflightOwnerError{err: errors.Join(err, ownerErr), cause: ownerErr}
		}
	}
	return err
}

func functionalPreflightDiagnostic(ctx context.Context, completion functionalPreflightCompletion, err error) string {
	cleanup := "unconfirmed"
	if completion.WorkerQuiesced && completion.ScratchRemoved && completion.StageRetired {
		cleanup = "confirmed"
	}
	state := completion.State
	if err != nil || cleanup != "confirmed" {
		state = "unavailable"
	}
	// An ownership timeout is an unavailable operation, not a caller stop.
	_, ownerFailed := err.(functionalPreflightOwnerError)
	if ctx.Err() != nil && !ownerFailed {
		// Caller deadlines are stops too; only the owner reports probe timeout.
		switch RunStatusForResult(RunResult{}, context.Cause(ctx)) {
		case RunStatusCanceled, RunStatusTimedOut:
			state = "canceled"
		default:
			state = "unavailable"
		}
	} else if state == "canceled" {
		state = "unavailable"
	}
	switch state {
	case "ready", "missing-python3", "venv-unavailable", "pip-unavailable", "worker-failed", "timed-out", "canceled":
	default:
		state = "unavailable"
	}
	return pythonVenvPreflightTool + "=" + state + " cleanup=" + cleanup
}

func functionalPreflightCleanupBudget(ctx context.Context) (context.Context, context.CancelFunc) {
	// Staging has completed. The new command's transport preparation and native
	// startup are separate from worker execution and the shared cleanup reserve.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), functionalPreflightDispatchAllowance)
	stop := context.AfterFunc(ctx, func() {
		timer := time.NewTimer(pythonVenvPreflightCleanupTime)
		defer timer.Stop()
		select {
		case <-timer.C:
			cancel()
		case <-cleanupCtx.Done():
		}
	})
	return cleanupCtx, func() { stop(); cancel() }
}

func functionalWSLPreflightHelper(budget time.Duration) string {
	workload := guardedWorkloadScript(
		fmt.Sprintf("deadline=$((SECONDS + %d))\n", max(1, int64((budget+time.Second-1)/time.Second))),
		"    if [ \"$SECONDS\" -ge \"$deadline\" ]; then : >\"$directory/.timed-out\"; break; fi\n", ".1")
	completed := "    [ -f \"$directory/.completion\" ] && [ ! -e \"$directory/scratch\" ] && [ ! -L \"$directory/scratch\" ] && exit 0\n"
	return composeGuardedControl(strings.NewReplacer(
		"@FUNCTIONAL_PRELUDE@", functionalPreflightCompletionScript+"\n",
		"@FUNCTIONAL_CLEANUP@", completed,
		"@FUNCTIONAL_CLEANUP_POLL@", completed,
		"@FUNCTIONAL_SCRATCH@", "mkdir -m 700 -- \"$directory/scratch\" || exit 74\n",
	).Replace(wslLinuxTemplate), workload, "bash")
}

func functionalPOSIXPreflightHelper(budget time.Duration, interpreter string) posixPreflightProgram {
	workload := guardedWorkloadScript(
		fmt.Sprintf("deadline=$((SECONDS + %d))\n", max(1, int64((budget+time.Second-1)/time.Second))),
		"    if [ \"$interrupted\" = 1 ]; then : >\"$directory/.cancel\"; break; fi\n"+
			"    if [ \"$SECONDS\" -ge \"$deadline\" ]; then : >\"$directory/.timed-out\"; break; fi\n", ".1")
	program := posixPreflightHelper(workload, "    while :; do IFS= read -r -t 1 -u 8 ignored || :; done\n", interpreter)
	program.nativeBudget = time.Duration(max(1, int64((budget+time.Second-1)/time.Second))) * time.Second
	return program
}

type posixPreflightProgram struct {
	interpreter  string
	source       string
	nativeBudget time.Duration
}

func preflightControlInterpreter(target SSHTarget) string {
	if target.TargetOS == targetMacOS {
		// Apple's native sh supports these supervisor primitives; generic sh may not.
		return "/bin/sh"
	}
	return "bash"
}

func posixPreflightHelper(workload, watch, interpreter string) posixPreflightProgram {
	source := strings.NewReplacer(
		"@FUNCTIONAL_PRELUDE@", strings.TrimSuffix(functionalPreflightCompletionScript, "\n"),
		"@FUNCTIONAL_WATCH@", watch,
	).Replace(functionalPreflightPOSIXTemplate)
	return posixPreflightProgram{interpreter: interpreter, source: composeGuardedControl(source, workload, interpreter)}
}

type posixPreflightResult struct {
	completion functionalPreflightCompletion
	nonce      string
}

func runPOSIXFunctionalPreflight(ctx context.Context, target SSHTarget, workdir string, env map[string]string, envFiles []string) (functionalPreflightCompletion, error) {
	result, err := runPOSIXPreflightWithScratch(ctx, target, functionalPOSIXPreflightHelper(pythonVenvPreflightExecutionTime, preflightControlInterpreter(target)), func(nonce, scratch string) string {
		return remotePortableWorkloadCommand(workdir, env, envFiles,
			pythonVenvPreflightWorkerAt(scratch), nil)
	}, io.Discard, io.Discard)
	return result.completion, err
}

// The stage, not its worker output, establishes quiescence and retirement.
// Execution uses the native owner's clock; transport and cleanup retain their
// independent allowances even for short diagnostic workers.
func runPOSIXPreflight(ctx context.Context, target SSHTarget, helper posixPreflightProgram, worker func(string) string, stdout, stderr io.Writer) (result posixPreflightResult, err error) {
	return runPOSIXPreflightWithScratch(ctx, target, helper, func(nonce, scratch string) string { return worker(nonce) }, stdout, stderr)
}

type endpointPreflightScratchKey struct{}

func runPOSIXPreflightWithScratch(ctx context.Context, target SSHTarget, helper posixPreflightProgram, worker func(string, string) string, stdout, stderr io.Writer) (result posixPreflightResult, err error) {
	ctx = context.WithValue(ctx, endpointPreflightScratchKey{}, true)
	ctx, native := newNativePreflightRuntime(ctx)
	runtimeCleanupCtx := ctx
	var cancelCleanup context.CancelFunc = func() {}
	defer func() { cancelCleanup() }()
	defer func() {
		err = errors.Join(err, native.finish(runtimeCleanupCtx, result.nonce, result.completion.StageRetired))
	}()
	nonce, err := randomHex(16)
	if err != nil {
		return result, err
	}
	result.nonce = nonce
	useNative := target.TargetOS == targetLinux && helper.nativeBudget > 0 && native.scope.selected()
	scratch := shellQuote("/tmp/crabbox-command-" + nonce + "/scratch")
	if !useNative {
		scratch = `"$CBX_PREFLIGHT_SCRATCH"`
	}
	command := worker(nonce, scratch)
	if !useNative {
		command = "CBX_PREFLIGHT_SCRATCH=${0%/*}/scratch\nexport CBX_PREFLIGHT_SCRATCH\n" + command
	}
	if len(command) > wslStageMaxCommand {
		return result, errors.New("functional preflight command exceeds stage limit")
	}
	remote := "export CBX_HELPER=" + shellQuote(helper.source) + "; exec " + shellQuote(helper.interpreter) + " -c \"$CBX_HELPER\" sh run " +
		`"${TMPDIR:-/tmp}/crabbox-command-` + nonce + `"` + " " + shellQuote(nonce) +
		fmt.Sprintf(" %d 0 %d %d", len(command), wslStageIdleTimeout.Milliseconds(), wsl2SignalGrace.Milliseconds())
	if useNative {
		if err := native.scope.validateLocal(ctx, target); err != nil {
			return result, err
		}
	}
	// Resolve a usable endpoint before starting the native operation's clock.
	// The nonce-bound operation itself is dispatched only once on that route.
	target.NoControlMaster = true
	prepareCtx, cancelPrepare := context.WithTimeout(ctx, sshTransportPreparationTimeout)
	defer cancelPrepare()
	if err := resolveSSHPortNoInput(prepareCtx, &target, "2", "1", io.Discard); err != nil {
		return result, err
	}
	if !useNative && helper.interpreter == "bash" {
		if err := requireLegacyBash(prepareCtx, target, ""); err != nil {
			return result, err
		}
	}
	if useNative {
		ctx, err = native.prepare(ctx, target)
		if err != nil {
			return result, err
		}
		remote = native.installed.runCommand(nonce, len(command), 0, helper.nativeBudget, "preflight", "finite")
		// Installation is a separate size-bounded setup phase; preserve the
		// ordinary workspace-preparation allowance after it finishes.
		var cancelNativePrepare context.CancelFunc
		prepareCtx, cancelNativePrepare = context.WithTimeout(ctx, sshTransportPreparationTimeout)
		defer cancelNativePrepare()
	}
	size := int64(len(command))
	prepared, err := prepareWorkspaceOwnerRemote(prepareCtx, target, remote, &size)
	if err != nil {
		return result, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, prepared.close(ctx, target))
		}
	}()
	var cleanupCtx context.Context
	cleanupCtx, cancelCleanup = functionalPreflightCleanupBudget(ctx)
	runtimeCleanupCtx = cleanupCtx
	// The helper owns the worker deadline. Its transport wrapper must remain
	// available for supervised cleanup; collection uses this same remaining clock.
	deadline, _ := cleanupCtx.Deadline()
	execCtx, cancelExec := context.WithDeadline(ctx, deadline)
	defer cancelExec()
	transport := sshTransportPreparation{command: prepared.command, direct: strings.NewReader(command), setupMarker: prepared.setupMarker}
	native.dispatched = native.installed != nil
	_, runErr := transport.runOnce(execCtx, target, "2", "1", stdout, stderr, false)
	if runErr == nil {
		runErr = context.Cause(execCtx)
	}
	result.completion, err = finishFunctionalPreflight(ctx, cleanupCtx, target, nonce, runErr)
	return result, err
}

func runWSLFunctionalPreflight(ctx context.Context, target SSHTarget, workdir string, env map[string]string, envFiles []string) (completion functionalPreflightCompletion, err error) {
	ctx, native := newNativePreflightRuntime(ctx)
	nonce, err := randomHex(16)
	if err != nil {
		return completion, err
	}
	defer func() { err = errors.Join(err, native.finish(ctx, nonce, completion.StageRetired)) }()
	if native.scope.selected() {
		if err := native.scope.validateLocal(ctx, target); err != nil {
			return completion, err
		}
		target.NoControlMaster = true
		prepareCtx, cancel := context.WithTimeout(ctx, sshTransportPreparationTimeout)
		err = resolveSSHPortNoInput(prepareCtx, &target, "2", "1", io.Discard)
		cancel()
		if err != nil {
			return completion, err
		}
		ctx, err = native.prepare(ctx, target)
		if err != nil {
			return completion, err
		}
	}
	command := remotePortableWorkloadCommand(workdir, env, envFiles,
		pythonVenvPreflightWorker("/tmp/crabbox-command-"+nonce+"/scratch"), nil)
	prepared, err := prepareWorkspaceOwnerRemote(ctx, target, command, nil)
	if err != nil {
		return completion, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, prepared.close(ctx, target))
		}
	}()
	limit := sshCommandLimit{execution: functionalPreflightSupervisorAllowance}
	program := wslStageProgram{source: functionalWSLPreflightHelper(pythonVenvPreflightExecutionTime), bootstrap: wslHelperBootstrap}
	if native.installed != nil {
		program, err = nativeWSLStageProgram(native.installed, "preflight", pythonVenvPreflightExecutionTime)
		if err != nil {
			return completion, err
		}
	}
	spool, err := newWSLStageSpoolWithProgram(prepared.command, nil, nil, 0, limit, program)
	if err != nil {
		return completion, err
	}
	defer func() {
		if closeErr := spool.close(); closeErr != nil {
			completion.State = ""
			err = errors.Join(err, closeErr)
		}
	}()
	spool.functionalNonce, spool.setupMarker = nonce, prepared.setupMarker
	runErr := spool.run(ctx, &target, "2", "1", io.Discard, io.Discard)
	if spool.functionalCleanup == nil {
		// No native dispatch occurred; do not infer a worker completion or
		// acquire Linux stage cleanup authority from a staging failure.
		return completion, runErr
	}
	native.dispatched = native.installed != nil
	return finishFunctionalPreflight(ctx, spool.functionalCleanup, target, nonce, runErr)
}

func finishFunctionalPreflight(ctx, cleanupCtx context.Context, target SSHTarget, nonce string, runErr error) (functionalPreflightCompletion, error) {
	action := "observe"
	if runErr != nil || ctx.Err() != nil {
		action = "cancel"
	}
	record, controlErr := runFunctionalPreflightControl(cleanupCtx, target, nonce, action)
	completion, parseErr := parseFunctionalPreflightCompletion(record, nonce)
	if controlErr != nil || parseErr != nil {
		return functionalPreflightCompletion{}, errors.Join(runErr, context.Cause(ctx), controlErr, parseErr)
	}
	if _, err := runFunctionalPreflightControl(cleanupCtx, target, nonce, "retire"); err != nil {
		completion.State = ""
		return completion, errors.Join(runErr, context.Cause(ctx), err)
	}
	completion.StageRetired = true
	if ctx.Err() != nil {
		completion.State = ""
		return completion, errors.Join(runErr, context.Cause(ctx))
	}
	if completion.State == "canceled" {
		completion.State = ""
		if runErr != nil {
			return completion, runErr
		}
		return completion, errors.New("functional preflight owner canceled before completion")
	}
	if runErr != nil {
		// An expected remote process exit may be diagnostic-only. A joined
		// transport or envelope-cleanup failure must retain its own outcome.
		processOutcome := runErr
		for {
			joined, ok := processOutcome.(interface{ Unwrap() []error })
			if !ok || len(joined.Unwrap()) != 1 {
				break
			}
			processOutcome = joined.Unwrap()[0]
		}
		if _, ok := processOutcome.(*exec.ExitError); !ok {
			completion.State = ""
			return completion, runErr
		}
		code := exitCode(processOutcome)
		expected := completion.State == "missing-python3" && code == pythonVenvMissingInterpreter ||
			completion.State == "venv-unavailable" && code == pythonVenvUnavailable ||
			completion.State == "pip-unavailable" && code == pythonVenvPipUnavailable ||
			completion.State == "timed-out" && code == 74 ||
			completion.State == "worker-failed" && code > 0 && code != 255
		if !expected {
			completion.State = ""
			return completion, runErr
		}
	}
	return completion, nil
}

// These controls only address the caller's nonce-bound stage. They deliberately
// use the transport's control boundary rather than register a second workload
// with the workspace owner while the original supervisor is still cleaning up.
func functionalPreflightControl(ctx context.Context, target SSHTarget, nonce, action string) ([]byte, error) {
	command, err := functionalPreflightControlCommand(nonce, action)
	if endpoint, _ := ctx.Value(endpointPreflightScratchKey{}).(bool); endpoint {
		command, err = posixPreflightControlCommand(nonce, action)
	}
	if err != nil {
		return nil, err
	}
	if native, ok := ctx.Value(nativeRuntimeContextKey{}).(*remoteNativeRuntime); ok {
		if nativeRuntimeRouteKey(target) != nativeRuntimeRouteKey(native.target) {
			return nil, errors.New("native runtime control target changed")
		}
		controlCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		out := newSynchronizedBuffer(functionalPreflightCompletionLimit + 1)
		if err := native.runMetadata(controlCtx, []string{"control", remoteruntime.Protocol, nonce, action}, &out); err != nil {
			return nil, errors.Join(errors.New("functional preflight cleanup unconfirmed"), err)
		}
		return out.Bytes(), nil
	}
	out := newSynchronizedBuffer(functionalPreflightCompletionLimit + 1)
	limit := sshCommandLimit{execution: 20 * time.Second}
	if isWindowsWSL2Target(target) {
		remote, controlErr := functionalPreflightWSLControlCommand(nonce, action)
		if controlErr != nil {
			return nil, controlErr
		}
		// Only this validated nonce/action program uses direct metadata dispatch.
		// A second workload stage would consume the original cleanup reserve.
		target.NoControlMaster, target.FallbackPorts = true, []string{}
		controlCtx, cancel := context.WithTimeout(ctx, limit.execution)
		defer cancel()
		transport := sshTransportPreparation{command: remote}
		_, err = transport.runOnce(controlCtx, target, "2", "1", &out, io.Discard, false)
		if err == nil {
			err = context.Cause(controlCtx)
		}
	} else {
		err = executePreparedSSH(ctx, &target, shellQuote(preflightControlInterpreter(target))+" -c "+shellQuote(command), nil, 0,
			limit, "2", "1", &out, io.Discard)
	}
	if err != nil {
		return nil, errors.Join(errors.New("functional preflight cleanup unconfirmed"), err)
	}
	return []byte(out.String()), nil
}

func functionalPreflightWSLControlCommand(nonce, action string) (string, error) {
	program, err := functionalPreflightControlCommand(nonce, action)
	if err != nil {
		return "", err
	}
	remote := PowershellCommand(strings.ReplaceAll(functionalPreflightWSLControlTemplate,
		"@PROGRAM@", base64.StdEncoding.EncodeToString([]byte(program))))
	if len(remote) >= wslStageLauncherCommandLimit {
		return "", errors.New("functional preflight control exceeds native command limit")
	}
	return remote, nil
}

func functionalPreflightControlCommand(nonce, action string) (string, error) {
	return preflightControlCommand(nonce, action, `/tmp/crabbox-command-$nonce`)
}

func posixPreflightControlCommand(nonce, action string) (string, error) {
	return preflightControlCommand(nonce, action, `"${TMPDIR:-/tmp}/crabbox-command-$nonce"`)
}

func preflightControlCommand(nonce, action, directory string) (string, error) {
	if len(nonce) != 32 || strings.Trim(nonce, "0123456789abcdef") != "" {
		return "", errors.New("invalid functional preflight stage identity")
	}
	if action != "observe" && action != "cancel" && action != "retire" {
		return "", errors.New("invalid functional preflight stage control")
	}
	return "nonce=" + shellQuote(nonce) + "\naction=" + shellQuote(action) + "\n" + `set -u
umask 077
directory=` + directory + `
[ -d "$directory" ] && [ ! -L "$directory" ] && [ -O "$directory" ] || exit 74
[ "$(cat "$directory/.nonce" 2>/dev/null)" = "$nonce" ] || exit 74
if [ "$action" = cancel ] && [ ! -e "$directory/.completion" ]; then
    : >"$directory/.cancel" || exit 74
fi
for ((i=0; i<150; i++)); do
    [ -e "$directory/.completion" ] && break
    sleep .1
done
[ -f "$directory/.completion" ] && [ ! -L "$directory/.completion" ] || exit 74
[ "$(wc -c <"$directory/.completion")" -le 256 ] || exit 74
if ! {
    IFS= read -r protocol && IFS= read -r recorded_nonce && IFS= read -r state &&
    IFS= read -r quiesced && IFS= read -r removed && IFS= read -r complete &&
    ! IFS= read -r extra && [ -z "$extra" ]
} <"$directory/.completion"; then exit 74; fi
[ "$protocol" = CBX-PREFLIGHT-1 ] && [ "$recorded_nonce" = "$nonce" ] &&
    [ "$quiesced" = worker-quiesced ] && [ "$removed" = scratch-removed ] &&
    [ "$complete" = complete ] || exit 74
case $state in
    ready|missing-python3|venv-unavailable|pip-unavailable|worker-failed|timed-out|canceled) ;;
    *) exit 74;;
esac
if [ "$action" = retire ]; then
    [ ! -e "$directory/scratch" ] && [ ! -L "$directory/scratch" ] || exit 74
    # Retirement follows the caller's successful completion validation. The
    # owner has published atomically and performs no subsequent stage writes.
    rm -rf -- "$directory" || exit 74
    [ ! -e "$directory" ] && [ ! -L "$directory" ] || exit 74
else
    cat "$directory/.completion"
fi
`, nil
}

const (
	pythonVenvPreflightTool                = "python3-venv"
	pythonVenvPreflightExecutionTime       = 90 * time.Second
	pythonVenvPreflightCleanupTime         = 30 * time.Second
	functionalPreflightSupervisorAllowance = wslStageIdleTimeout + pythonVenvPreflightExecutionTime + 2*wsl2SignalGrace + wslStageCompletionMargin
	functionalPreflightDispatchAllowance   = sshTransportPreparationTimeout + wslStageIdleTimeout + pythonVenvPreflightExecutionTime + pythonVenvPreflightCleanupTime
	pythonVenvMissingInterpreter           = 20
	pythonVenvUnavailable                  = 21
	pythonVenvPipUnavailable               = 22
	functionalPreflightCompletionLimit     = remoteruntime.CompletionLimit
)

type functionalPreflightCompletion = remoteruntime.Completion

// Only the stage owner may publish this record, after its children are reaped
// and scratch is removed. Worker output is never accepted as an acknowledgement.
func parseFunctionalPreflightCompletion(record []byte, nonce string) (functionalPreflightCompletion, error) {
	return remoteruntime.ParseCompletion(record, nonce)
}

// The stage owns scratch and cleanup. The worker reports capability only;
// its exit status never establishes quiescence or successful removal.
func pythonVenvPreflightWorker(scratch string) string {
	return pythonVenvPreflightWorkerAt(shellQuote(scratch))
}

func pythonVenvPreflightWorkerAt(scratch string) string {
	return "if ! python3 -I -B -c pass </dev/null >/dev/null 2>&1; then exit 20; fi\n" +
		"TMPDIR=" + scratch + " TMP=" + scratch + " TEMP=" + scratch +
		" python3 -I -B -c " + shellQuote(pythonVenvPreflightScript) + " " + scratch + " >/dev/null 2>&1"
}

const pythonVenvPreflightScript = `import os
import subprocess
import sys

try:
    import venv
except ImportError:
    sys.exit(21)

environment = os.path.join(sys.argv[1], "venv")
try:
    venv.EnvBuilder(with_pip=False).create(environment)
except Exception:
    sys.exit(21)

python = os.path.join(environment, "bin", "python")
def invoke(arguments):
    try:
        return subprocess.run(
            [python, "-I", "-B"] + arguments,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        ).returncode == 0
    except OSError:
        return False

if not invoke(["-c", "import sys; sys.exit(sys.prefix == sys.base_prefix)"]):
    sys.exit(21)
if not invoke(["-m", "ensurepip", "--default-pip"]):
    sys.exit(22)
if not invoke(["-m", "pip", "--version"]):
    sys.exit(22)
`
