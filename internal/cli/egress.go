package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"nhooyr.io/websocket"
)

const (
	defaultEgressListen     = "127.0.0.1:3128"
	egressRemoteBinary      = "/tmp/crabbox-egress-client"
	egressRemoteLog         = "/tmp/crabbox-egress-client.log"
	egressMaxMessageBytes   = 2 * 1024 * 1024
	egressCopyChunkBytes    = 32 * 1024
	egressClientQueueBytes  = 8 * egressCopyChunkBytes
	egressOpenTimeout       = 20 * time.Second
	egressDialTimeout       = 15 * time.Second
	egressRemoteReadyWait   = 5 * time.Second
	egressDaemonRestartWait = 1 * time.Second
	egressDaemonFatalCode   = 4
	egressTicketStdinArg    = "--internal-ticket-stdin"
	egressTicketChildArg    = "--internal-ticket-child"
	egressStopSessionArg    = "--internal-stop-session"
)

type egressProxyMessage struct {
	Type  string `json:"type"`
	ID    string `json:"id,omitempty"`
	Host  string `json:"host,omitempty"`
	Port  string `json:"port,omitempty"`
	Body  string `json:"body,omitempty"`
	Error string `json:"error,omitempty"`
}

type egressOpenResult struct {
	err error
}

type egressClientConn struct {
	conn            net.Conn
	ready           bool
	queue           [][]byte
	queuedBytes     int
	draining        bool
	closeAfterDrain bool
}

func (a App) egress(ctx context.Context, args []string) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		a.printEgressHelp()
		if len(args) == 0 {
			return Exit(2, "missing egress subcommand")
		}
		return nil
	}
	switch args[0] {
	case "host":
		return a.egressHost(ctx, args[1:])
	case "client":
		return a.egressClient(ctx, args[1:])
	case "start", "run":
		return a.egressStart(ctx, args[1:], args[0] == "run")
	case "status":
		return a.egressStatus(ctx, args[1:])
	case "stop":
		return a.egressStop(ctx, args[1:])
	default:
		a.printEgressHelp()
		return Exit(2, "unknown egress subcommand %q", args[0])
	}
}

func (a App) printEgressHelp() {
	fmt.Fprintln(a.Stdout, `Usage:
  crabbox egress start --id <lease-id-or-slug> --profile discord [--daemon]
  crabbox egress run --id <lease-id-or-slug> --allow <hosts> [--claim-env NAME=HTTPS_URL] [--script-stdin] -- <command...>
  crabbox egress host --id <lease-id-or-slug> --profile discord
  crabbox egress client --id <lease-id-or-slug> --listen 127.0.0.1:3128
  crabbox egress status --id <lease-id-or-slug>
  crabbox egress stop --id <lease-id-or-slug> [--session <session-id>]

Mediated egress lets a lease-local browser/app proxy exit through the machine
running the egress host agent. The coordinator only mediates paired WebSocket
bridges; the host agent opens the real outbound TCP connections.

Use start or host --upstream-proxy-env <name> to chain those connections through
a trusted HTTP(S) CONNECT proxy named by a local environment variable.
Use --allow-public-destinations to allow any public destination while continuing
to block private, loopback, link-local, and reserved addresses.`)
}

func (a App) egressHost(ctx context.Context, args []string) error {
	defaults := defaultConfig()
	fs := newFlagSet("egress host", a.Stderr)
	provider := registerProviderSelectionFlag(fs, defaults, "provider: hetzner or aws")
	id := fs.String("id", "", "lease id or slug")
	coordinatorURL := fs.String("coordinator", "", "coordinator URL override")
	ticket := fs.String("ticket", "", "pre-created egress host ticket")
	sessionID := fs.String("session", "", "egress session id")
	profile := fs.String("profile", "", "egress profile name")
	allowCSV := fs.String("allow", "", "comma-separated allowed host patterns")
	allowPublic := fs.Bool("allow-public-destinations", false, "permit any public destination; private and reserved addresses remain blocked")
	upstreamProxyEnv := fs.String("upstream-proxy-env", "", "local environment variable containing a trusted HTTP(S) CONNECT proxy URL")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	setIDFromFirstArg(fs, id)
	allow := egressAllowlist(*profile, splitCSV(*allowCSV))
	if *allowPublic {
		allow = append([]string{"*"}, allow...)
	}
	if *id == "" {
		return Exit(2, "usage: crabbox egress host --id <lease-id-or-slug> --profile <name>|--allow <hosts>")
	}
	if len(allow) == 0 {
		return Exit(2, "egress host requires --profile, --allow, or --allow-public-destinations; refusing to start an open proxy")
	}
	var upstream *egressUpstreamProxy
	if flagWasSet(fs, "upstream-proxy-env") {
		var err error
		upstream, err = egressUpstreamProxyFromEnv(*upstreamProxyEnv)
		if err != nil {
			return err
		}
	}
	coord, leaseID, err := a.egressCoordinatorAndLease(ctx, *provider, *coordinatorURL, *id, *ticket, flagWasSet(fs, "coordinator"))
	if err != nil {
		return err
	}
	bridge, err := a.connectEgressHost(ctx, coord, leaseID, *ticket, *sessionID, *profile, allow)
	if err != nil {
		return err
	}
	return egressServeError(bridge.serveHost(ctx, allow, upstream))
}

func (a App) egressClient(ctx context.Context, args []string) error {
	if len(args) == 3 && args[0] == egressReticketArg {
		return deliverRunClientTicket(ctx, args[1], args[2], a.input())
	}
	if len(args) == 1 && args[0] == egressIdentityArg {
		return json.NewEncoder(a.Stdout).Encode(currentEgressRuntimeIdentity())
	}
	if len(args) > 0 && args[0] == egressStopSessionArg {
		fs := newFlagSet("egress client session cleanup", a.Stderr)
		id := fs.String("id", "", "lease id")
		session := fs.String("session", "", "egress session id")
		if err := parseFlags(fs, args[1:]); err != nil {
			return err
		}
		if *id == "" || *session == "" || fs.NArg() != 0 {
			return Exit(2, "egress client session cleanup requires --id and --session")
		}
		return stopLocalEgressClientSession(ctx, *id, *session)
	}
	// This positional dispatch token is private, never a registered CLI flag.
	// Keep "egress client" intact for the existing remote cleanup identity.
	bootstrap := len(args) > 0 && args[0] == egressTicketStdinArg
	stdinTicket := bootstrap || (len(args) > 0 && args[0] == egressTicketChildArg)
	if stdinTicket {
		args = args[1:]
	}
	recoverRun := stdinTicket && len(args) > 0 && args[0] == egressRunClientArg
	if recoverRun {
		args = args[1:]
	}
	defaults := defaultConfig()
	fs := newFlagSet("egress client", a.Stderr)
	options := registerEgressClientFlags(fs, defaults)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if stdinTicket {
		if flagWasSet(fs, "ticket") {
			return Exit(2, "internal egress ticket input cannot be combined with --ticket")
		}
		if fs.NArg() != 0 {
			return Exit(2, "unexpected positional arguments for internal egress ticket input")
		}
		value, err := readEgressTicketStdin(a.input())
		if err != nil {
			return err
		}
		*options.ticket = value
	}
	setIDFromFirstArg(fs, options.id)
	if *options.id == "" {
		return Exit(2, "usage: crabbox egress client --id <lease-id-or-slug> [--listen 127.0.0.1:3128]")
	}
	if err := validateEgressListen(*options.listen); err != nil {
		return err
	}
	if bootstrap {
		unlock, err := admitEgressClientSession(ctx, *options.id, *options.sessionID)
		if err != nil {
			return err
		}
		defer unlock()
		if recoverRun {
			args = append([]string{egressRunClientArg}, args...)
		}
		return a.startEgressClientProcess(args, *options.ticket)
	}
	coord, leaseID, err := a.egressCoordinatorAndLease(ctx, *options.provider, *options.coordinatorURL, *options.id, *options.ticket, flagWasSet(fs, "coordinator"))
	if err != nil {
		return err
	}
	bridge, err := connectEgressBridge(ctx, coord, leaseID, "client", *options.ticket, *options.sessionID, "", nil)
	if err != nil {
		if fatalEgressBridgeSetupError(err) {
			return Exit(egressDaemonFatalCode, "egress lease unavailable: %v", err)
		}
		return err
	}
	fmt.Fprintf(a.Stdout, "egress client: connected lease=%s session=%s listen=%s\n", leaseID, bridge.sessionID, *options.listen)
	if recoverRun {
		return a.serveRecoverableRunClient(ctx, coord, leaseID, *options.sessionID, *options.listen, bridge)
	}
	return egressServeError(bridge.serveClient(ctx, *options.listen))
}

type egressClientFlags struct {
	provider, id, coordinatorURL, ticket, sessionID, listen *string
}

func registerEgressClientFlags(fs *flag.FlagSet, defaults Config) egressClientFlags {
	return egressClientFlags{
		provider:       registerProviderSelectionFlag(fs, defaults, "provider: hetzner or aws"),
		id:             fs.String("id", "", "lease id or slug"),
		coordinatorURL: fs.String("coordinator", "", "coordinator URL override"),
		ticket:         fs.String("ticket", "", "pre-created egress client ticket"),
		sessionID:      fs.String("session", "", "egress session id"),
		listen:         fs.String("listen", defaultEgressListen, "lease-local proxy listen address"),
	}
}

func readEgressTicketStdin(r io.Reader) (string, error) {
	value, err := readCredentialInput(r)
	if closer, ok := r.(io.Closer); ok {
		if closeErr := closer.Close(); closeErr != nil {
			return "", Exit(2, "close egress ticket input failed")
		}
	}
	switch err {
	case errCredentialInputTooLarge:
		return "", Exit(2, "egress ticket input exceeds %d bytes", credentialInputMaxBytes)
	case errCredentialInputEmpty:
		return "", Exit(2, "egress ticket input is empty")
	case nil:
	default:
		// Reader errors can contain input bytes. Never echo them into helper logs.
		return "", Exit(2, "read egress ticket input failed")
	}
	if len(value) != len("egress_")+32 || !strings.HasPrefix(value, "egress_") || strings.Trim(value[len("egress_"):], "0123456789abcdef") != "" {
		return "", Exit(2, "malformed egress ticket input")
	}
	return value, nil
}

func (a App) startEgressClientProcess(args []string, ticket string) error {
	// The remote shell already opened the existing log. Only pass file handles:
	// detached children must not depend on os/exec copy goroutines or SSH pipes.
	logs := make([]*os.File, 0, 2)
	for _, output := range []io.Writer{a.Stdout, a.Stderr} {
		file, ok := output.(*os.File)
		if !ok {
			return Exit(2, "egress client bootstrap requires regular log files")
		}
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			return Exit(2, "egress client bootstrap requires regular log files")
		}
		logs = append(logs, file)
	}
	exe, err := os.Executable()
	if err != nil {
		return Exit(2, "resolve egress client executable failed")
	}
	cmd := exec.Command(exe, append([]string{"egress", "client", egressTicketChildArg}, args...)...)
	cmd.Stdout, cmd.Stderr = logs[0], logs[1]
	return launchEgressClientProcess(cmd, ticket)
}

func launchEgressClientProcess(cmd *exec.Cmd, ticket string) error {
	reader, writer, err := os.Pipe()
	if err != nil {
		return Exit(2, "create egress client input pipe failed")
	}
	defer reader.Close()
	defer writer.Close()
	cmd.Stdin = reader
	configureDaemonCommand(cmd)
	if err := cmd.Start(); err != nil {
		return Exit(5, "start detached egress client failed")
	}
	if err := reader.Close(); err != nil {
		_ = stopDaemonProcess(cmd.Process, cmd.Process.Pid)
		_ = cmd.Wait()
		return Exit(5, "close egress client input reader failed")
	}
	return completeEgressClientLaunch(cmd, writer, ticket)
}

func completeEgressClientLaunch(cmd *exec.Cmd, input io.WriteCloser, ticket string) (err error) {
	pid := cmd.Process.Pid
	defer func() {
		_ = input.Close()
		if err != nil {
			// Kill and reap even if EOF has already let the bridge start.
			if stopErr := stopDaemonProcess(cmd.Process, pid); stopErr != nil {
				err = errors.Join(err, Exit(5, "cleanup detached egress client failed"))
			}
			_ = cmd.Wait()
		}
	}()
	if n, writeErr := io.WriteString(input, ticket); writeErr != nil || n != len(ticket) {
		return Exit(5, "write egress client ticket input failed")
	}
	if err := input.Close(); err != nil {
		return Exit(5, "close egress client ticket input failed")
	}
	if err := cmd.Process.Release(); err != nil {
		return Exit(5, "release detached egress client failed")
	}
	return nil
}

func (a App) egressStart(ctx context.Context, args []string, runMode bool) (err error) {
	defaults := defaultConfig()
	name := "egress start"
	commandApp := a
	if runMode {
		name = "egress run"
		a.Stdout = a.Stderr
	}
	fs := newFlagSet(name, a.Stderr)
	provider := registerProviderSelectionFlag(fs, defaults, "provider: hetzner or aws")
	id := fs.String("id", "", "lease id or slug")
	profile := fs.String("profile", "", "egress profile name")
	allowCSV := fs.String("allow", "", "comma-separated allowed host patterns")
	allowPublic := fs.Bool("allow-public-destinations", false, "permit any public destination; private and reserved addresses remain blocked")
	upstreamProxyEnv := fs.String("upstream-proxy-env", "", "local environment variable containing a trusted HTTP(S) CONNECT proxy URL")
	listen := fs.String("listen", defaultEgressListen, "lease-local proxy listen address")
	var coordinatorURL, claimEnv string
	var daemon, scriptStdin, noSync, noHydrate bool
	if runMode {
		fs.StringVar(&claimEnv, "claim-env", "", "claim a bearer for the command environment: NAME=https://host/path (nonsecret locator)")
		fs.BoolVar(&scriptStdin, "script-stdin", false, "upload and run a script from stdin, with command arguments after --")
		fs.BoolVar(&noSync, "no-sync", false, "skip local file transfer")
		fs.BoolVar(&noHydrate, "no-hydrate", false, "skip configured Actions hydration")
	} else {
		fs.StringVar(&coordinatorURL, "coordinator", "", "coordinator URL override")
		fs.BoolVar(&daemon, "daemon", false, "start the local host bridge in the background")
	}
	targetFlags := registerTargetFlags(fs, defaults)
	networkFlags := registerNetworkModeFlag(fs, defaults)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if !runMode {
		setIDFromFirstArg(fs, id)
	}
	if *id == "" {
		return Exit(2, "usage: crabbox %s --id <lease-id-or-slug> --profile <name>|--allow <hosts>", name)
	}
	if runMode && fs.NArg() == 0 && !scriptStdin {
		return Exit(2, "egress run requires a command after -- or --script-stdin")
	}
	command := fs.Args()
	if flagWasSet(fs, "claim-env") {
		proxy, err := egressClaimProxy(*listen)
		if err != nil {
			return err
		}
		*listen = proxy.Host // bind and claim through the same literal loopback address
		command, err = commandApp.prepareClaimCommand(claimEnv, *listen, command)
		if err != nil {
			return err
		}
	}
	if scriptStdin {
		script, err := loadRunScript("", true, a.input())
		if err != nil {
			return err
		}
		commandApp.Stdin = bytes.NewReader(script.Data)
	}
	allow := egressAllowlist(*profile, splitCSV(*allowCSV))
	if *allowPublic {
		allow = append([]string{"*"}, allow...)
	}
	if len(allow) == 0 {
		return Exit(2, "%s requires --profile, --allow, or --allow-public-destinations; refusing to start an open proxy", name)
	}
	if err := validateEgressListen(*listen); err != nil {
		return err
	}
	var upstream *egressUpstreamProxy
	if flagWasSet(fs, "upstream-proxy-env") {
		upstream, err = egressUpstreamProxyFromEnv(*upstreamProxyEnv)
		if err != nil {
			return err
		}
		commandApp.runEnvDenylist = append(commandApp.runEnvDenylist, *upstreamProxyEnv)
	}
	cfg, err := loadLeaseTargetConfig(fs, *provider, targetFlags, networkFlags, leaseTargetConfigOptions{LeaseID: *id, SynthesizedInputs: a.synthesizedFlagInputs})
	if err != nil {
		return err
	}
	if runMode {
		cfg.runEnvDenylist = commandApp.runEnvDenylist // protect SSH probes and helper installation before run starts
	}
	cfg, err = egressStartCoordinatorConfig(cfg, coordinatorURL)
	if err != nil {
		return err
	}
	recordConfigInput(&cfg, configInputGeneric, configInputFlag, flagWasSet(fs, "coordinator") && strings.TrimSpace(coordinatorURL) != "")
	coord, useCoordinator, err := newTargetCoordinatorClient(cfg)
	if err != nil {
		return err
	}
	if !useCoordinator || !coord.hasConfiguredAuth() {
		return Exit(2, "%s requires a configured coordinator login; run crabbox login --url <broker-url> first", name)
	}
	server, target, leaseID, err := a.resolveNetworkLeaseTarget(ctx, cfg, *id, true)
	if err != nil {
		return err
	}
	if err := enforceManagedLeaseCapabilities(cfg, server, leaseID); err != nil {
		return err
	}
	unlockDaemon, err := acquireEgressDaemonLock(ctx, leaseID)
	if err != nil {
		return Exit(2, "acquire egress daemon lock: %v", err)
	}
	daemonLockHeld := true
	releaseDaemonLock := func() {
		if daemonLockHeld {
			daemonLockHeld = false
			unlockDaemon()
		}
	}
	defer releaseDaemonLock()
	if runMode {
		current, err := coord.EgressStatus(ctx, leaseID)
		if err != nil {
			return err
		}
		active := current.Active
		if current.HostConnected != nil && current.ClientConnected != nil {
			active = *current.HostConnected || *current.ClientConnected
		}
		if active {
			return Exit(2, "lease already has active egress; use an exclusively owned lease or stop its existing egress first")
		}
	}
	sessionID := newLocalEgressSessionID()
	fmt.Fprintf(a.Stdout, "egress session: lease=%s session=%s\n", leaseID, sessionID)
	if err := a.installRemoteEgressClient(ctx, target); err != nil {
		return err
	}
	if runMode {
		defer func() {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			if cleanupErr := stopRemoteEgressClientSession(cleanupCtx, target, leaseID, sessionID); cleanupErr != nil {
				// main prints one ExitError; retain every failure in its message.
				err = Exit(ExitCodeForError(err, 5), "%v", errors.Join(err, cleanupErr))
			}
		}()
	}
	clientTicket, err := a.prepareEgressClientCutover(ctx, coord, leaseID, sessionID, *profile, allow)
	if err != nil {
		return err
	}
	remote := remoteEgressClientCommand(coord.BaseURL, leaseID, sessionID, *listen, runMode)
	if err := runSSHInputQuiet(ctx, target, remote, clientTicket.Ticket); err != nil {
		return Exit(5, "start remote egress client: %v", err)
	}
	if err := waitRemoteEgressClient(ctx, target, *listen); err != nil {
		return err
	}
	fmt.Fprintf(a.Stdout, "egress client: lease=%s listen=%s log=%s\n", leaseID, *listen, egressRemoteLog)
	if daemon {
		hostArgs := []string{
			"host", "--provider", cfg.Provider,
			"--id", leaseID,
			"--coordinator", coord.BaseURL,
			"--session", sessionID,
			"--allow", strings.Join(allow, ","),
		}
		if *allowPublic {
			hostArgs = append(hostArgs, "--allow-public-destinations")
		}
		if *profile != "" {
			hostArgs = append(hostArgs, "--profile", *profile)
		}
		if *upstreamProxyEnv != "" {
			hostArgs = append(hostArgs, "--upstream-proxy-env", *upstreamProxyEnv)
		}
		return a.startEgressHostDaemonLocked(leaseID, hostArgs, target.ChildEnvDenylist)
	}
	bridge, err := a.connectEgressHost(ctx, coord, leaseID, "", sessionID, *profile, allow)
	if overload, ok := errors.AsType[egressHostUpgradeOverload](err); runMode && ok {
		bridge, err = a.retryInitialEgressHost(ctx, coord, leaseID, sessionID, *profile, allow, overload.delay)
	}
	if err != nil {
		return err
	}
	releaseDaemonLock()
	if !runMode {
		return egressServeError(bridge.serveHost(ctx, allow, upstream))
	}
	runArgs := []string{"--id", leaseID, "--provider", cfg.Provider, "--target", targetLinux, "--network", string(cfg.Network)}
	if scriptStdin {
		runArgs = append(runArgs, "--script-stdin")
	}
	if noSync {
		runArgs = append(runArgs, "--no-sync")
	}
	if noHydrate {
		runArgs = append(runArgs, "--no-hydrate")
	}
	recoverHost := func(ctx context.Context) (*egressBridge, error) {
		return a.reconnectRunEgress(ctx, coord, target, leaseID, sessionID, *profile, allow)
	}
	return commandApp.runWithEgress(ctx, bridge, allow, upstream, append(append(runArgs, "--"), command...), recoverHost)
}

func (a App) connectEgressHost(ctx context.Context, coord *CoordinatorClient, leaseID, ticket, sessionID, profile string, allow []string) (*egressBridge, error) {
	bridge, err := connectEgressBridge(ctx, coord, leaseID, "host", ticket, sessionID, profile, allow)
	if err != nil {
		if fatalEgressBridgeSetupError(err) {
			return nil, Exit(egressDaemonFatalCode, "egress lease unavailable: %v", err)
		}
		return nil, err
	}
	fmt.Fprintf(a.Stdout, "egress host: connected lease=%s session=%s profile=%s allow=%s\n", leaseID, bridge.sessionID, blank(profile, "-"), strings.Join(allow, ","))
	return bridge, nil
}

type egressHostUpgradeOverload struct {
	error
	delay time.Duration
}

func (a App) retryInitialEgressHost(ctx context.Context, coord *CoordinatorClient, leaseID, sessionID, profile string, allow []string, delay time.Duration) (*egressBridge, error) {
	ctx, cancel := context.WithTimeout(ctx, coordinatorControlTimeout)
	defer cancel()
	ctx = withCoordinatorPollReads(ctx)
	if err := sleepContext(ctx, delay); err != nil {
		return nil, err
	}
	checkPeers := func(hostConnected bool) error {
		status, err := coord.EgressStatus(ctx, leaseID)
		if err != nil {
			return err
		}
		if !status.Active || status.LeaseID != leaseID || status.SessionID != sessionID ||
			status.ClientConnected == nil || !*status.ClientConnected || status.HostConnected == nil || *status.HostConnected != hostConnected {
			return errors.New("egress session changed during host setup")
		}
		return ctx.Err()
	}
	if err := checkPeers(false); err != nil {
		return nil, err
	}
	// The failed upgrade may have consumed its ticket. Keep the original guest.
	ticket, err := coord.CreateEgressTicket(ctx, leaseID, "host", sessionID, profile, allow)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(ticket.Ticket) == "" || ticket.LeaseID != leaseID || ticket.SessionID != sessionID || ticket.Role != "host" {
		return nil, errors.New("invalid egress host ticket for the existing session")
	}
	bridge, err := a.connectEgressHost(ctx, coord, leaseID, ticket.Ticket, sessionID, profile, allow)
	if err != nil {
		return nil, err
	}
	if err := checkPeers(true); err != nil {
		bridge.close()
		return nil, err
	}
	return bridge, nil
}

func egressServeError(err error) error {
	if replacedEgressSessionClose(err) {
		return Exit(egressDaemonFatalCode, "egress session replaced: %v", err)
	}
	return err
}

func (a App) runWithEgress(ctx context.Context, bridge *egressBridge, allow []string, upstream *egressUpstreamProxy, args []string, reconnect func(context.Context) (*egressBridge, error)) error {
	ctx, cancel := context.WithCancelCause(ctx)
	finished := errors.New("egress command finished")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			err := bridge.serveHost(ctx, allow, upstream)
			if ctx.Err() != nil {
				return
			}
			if reason := runDisconnectReason(err, "client"); reconnect != nil && reason != "" {
				fmt.Fprintf(a.Stderr, "egress transport lost (%s); reconnecting existing session\n", reason)
				retry, finish := context.WithTimeout(ctx, egressRunReconnectWait)
				bridge, err = reconnect(retry)
				finish()
				if err == nil {
					continue
				}
			}
			cancel(fmt.Errorf("egress bridge ended: %w", egressServeError(err)))
			return
		}
	}()
	err := a.runCommand(ctx, args)
	cancel(finished)
	<-done
	if cause := context.Cause(ctx); cause != finished {
		err = Exit(ExitCodeForError(err, 1), "%v", errors.Join(err, cause))
	}
	return err
}

func (a App) prepareEgressClientCutover(ctx context.Context, coord *CoordinatorClient, leaseID, sessionID, profile string, allow []string) (CoordinatorEgressTicket, error) {
	clientTicket, err := coord.CreateEgressTicket(ctx, leaseID, "client", sessionID, profile, allow)
	if err != nil {
		return CoordinatorEgressTicket{}, err
	}
	// Stop the old host daemon before the new daemon or foreground session
	// activates (the remote client start in egressStart). The coordinator keeps
	// one active egress session per lease, and the old supervisor restarts its
	// host on any non-fatal exit, so a still-running old daemon would reconnect
	// its prior session and clobber the replacement mid-cutover. The brief
	// no-daemon window until the new host starts is the accepted tradeoff; the
	// stop stays after ticket minting so preflight failures preserve the working
	// daemon.
	if stopped, err := a.stopEgressHostDaemonLocked(leaseID); err != nil {
		return CoordinatorEgressTicket{}, err
	} else if stopped {
		fmt.Fprintln(a.Stdout, "egress host daemon: replacing previous daemon")
	}
	return clientTicket, nil
}

func (a App) egressStatus(ctx context.Context, args []string) error {
	defaults := defaultConfig()
	fs := newFlagSet("egress status", a.Stderr)
	provider := registerProviderSelectionFlag(fs, defaults, "provider: hetzner or aws")
	id := fs.String("id", "", "lease id or slug")
	coordinatorURL := fs.String("coordinator", "", "coordinator URL override")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	setIDFromFirstArg(fs, id)
	if *id == "" {
		return Exit(2, "usage: crabbox egress status --id <lease-id-or-slug>")
	}
	coord, leaseID, err := a.egressCoordinatorAndLease(ctx, *provider, *coordinatorURL, *id, "", flagWasSet(fs, "coordinator"))
	if err != nil {
		return err
	}
	status, err := coord.EgressStatus(ctx, leaseID)
	if err != nil {
		return err
	}
	fmt.Fprintln(a.Stdout, formatEgressStatus(status))
	return nil
}

func formatEgressStatus(status CoordinatorEgressStatus) string {
	if status.HostConnected == nil || status.ClientConnected == nil {
		return fmt.Sprintf("egress: lease=%s active=%t", status.LeaseID, status.Active)
	}
	return fmt.Sprintf("egress: lease=%s session=%s profile=%s host=%t client=%t allow=%s public-destinations=%t", status.LeaseID, blank(status.SessionID, "-"), blank(status.Profile, "-"), *status.HostConnected, *status.ClientConnected, strings.Join(status.Allow, ","), slices.Contains(status.Allow, "*"))
}

func (a App) egressStop(ctx context.Context, args []string) error {
	defaults := defaultConfig()
	fs := newFlagSet("egress stop", a.Stderr)
	provider := registerProviderSelectionFlag(fs, defaults, "provider: hetzner or aws")
	id := fs.String("id", "", "lease id or slug")
	sessionID := fs.String("session", "", "stop only the matching lease-side client session; leave host daemons untouched")
	targetFlags := registerTargetFlags(fs, defaults)
	networkFlags := registerNetworkModeFlag(fs, defaults)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	setIDFromFirstArg(fs, id)
	if *id == "" {
		return Exit(2, "usage: crabbox egress stop --id <lease-id-or-slug>")
	}
	cfg, cfgErr := loadLeaseTargetConfig(fs, *provider, targetFlags, networkFlags, leaseTargetConfigOptions{LeaseID: *id})
	leaseID := *id
	var target SSHTarget
	resolved := false
	if cfgErr == nil {
		if _, resolvedTarget, resolvedLeaseID, resolveErr := a.resolveNetworkLeaseTarget(ctx, cfg, *id, true); resolveErr == nil {
			target = resolvedTarget
			leaseID = resolvedLeaseID
			resolved = true
		}
	}
	if flagWasSet(fs, "session") {
		if strings.TrimSpace(*sessionID) == "" {
			return Exit(2, "egress stop --session requires a nonempty session id")
		}
		if !resolved {
			return Exit(2, "egress stop --session requires a reachable lease target")
		}
		if target.TargetOS != "" && target.TargetOS != targetLinux {
			return Exit(2, "egress stop --session only supports Linux lease targets")
		}
	}
	unlock, err := acquireEgressDaemonLocks(ctx, *id, leaseID)
	if err != nil {
		return Exit(2, "acquire egress daemon locks: %v", err)
	}
	defer unlock()
	if flagWasSet(fs, "session") {
		cleanupCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := stopRemoteEgressClientSession(cleanupCtx, target, leaseID, *sessionID); err != nil {
			return err
		}
		fmt.Fprintf(a.Stdout, "egress remote client: stopped lease=%s session=%s\n", leaseID, *sessionID)
		return nil
	}
	stoppedLocal := false
	seen := map[string]bool{}
	for _, daemonID := range []string{*id, leaseID} {
		if seen[daemonID] {
			continue
		}
		seen[daemonID] = true
		stopped, stopErr := a.stopEgressHostDaemonLocked(daemonID)
		if stopErr != nil {
			return stopErr
		}
		stoppedLocal = stoppedLocal || stopped
	}
	if resolved {
		_ = runSSHQuiet(ctx, target, remoteStopEgressClientCommand())
		fmt.Fprintf(a.Stdout, "egress remote client: stopped lease=%s\n", leaseID)
	}
	if !stoppedLocal {
		fmt.Fprintf(a.Stdout, "egress host daemon: no local daemon for %s\n", *id)
	}
	return nil
}

func (a App) egressCoordinatorAndLease(ctx context.Context, provider, coordinatorURL, id, ticket string, coordinatorFlag bool) (*CoordinatorClient, string, error) {
	if a.egressClientRuntime {
		if strings.TrimSpace(ticket) == "" || strings.TrimSpace(coordinatorURL) == "" {
			return nil, "", Exit(2, "runtime egress client requires --coordinator and a one-use ticket")
		}
		// The restricted lease helper has no provider registry or login secrets.
		cfg := Config{Coordinator: strings.TrimRight(strings.TrimSpace(coordinatorURL), "/")}
		coord, _, err := newCoordinatorClient(cfg)
		return coord, id, err
	}
	cfg, err := loadConfig()
	if err != nil {
		return nil, "", err
	}
	cfg.Provider = provider
	markSynthesizedFlagInputs(&cfg, a.synthesizedFlagInputs)
	if strings.TrimSpace(coordinatorURL) != "" {
		cfg.Coordinator = strings.TrimRight(strings.TrimSpace(coordinatorURL), "/")
		markCoordinatorDestinationExplicit(&cfg)
		recordConfigInput(&cfg, configInputGeneric, configInputFlag, coordinatorFlag)
	}
	coord, useCoordinator, err := newTargetCoordinatorClient(cfg)
	if err != nil {
		return nil, "", err
	}
	if !useCoordinator || coord == nil || coord.BaseURL == "" {
		return nil, "", Exit(2, "egress requires a configured coordinator")
	}
	if strings.TrimSpace(ticket) != "" {
		return coord, id, nil
	}
	if !coord.hasConfiguredAuth() {
		return nil, "", Exit(2, "egress requires a configured coordinator login; run crabbox login --url <broker-url> first")
	}
	lease, err := coord.GetLease(ctx, id)
	if err != nil {
		return nil, "", err
	}
	return coord, lease.ID, nil
}

type egressBridge struct {
	ws          *websocket.Conn
	sessionID   string
	writeMu     sync.Mutex
	mu          sync.Mutex
	conns       map[string]net.Conn
	hostPending map[string]context.CancelFunc
	clientConns map[string]*egressClientConn
	pending     map[string]chan egressOpenResult
}

func connectEgressBridge(ctx context.Context, coord *CoordinatorClient, leaseID, role, ticket, sessionID, profile string, allow []string) (*egressBridge, error) {
	if strings.TrimSpace(ticket) == "" {
		resolvedSessionID, err := reusableEgressSessionID(ctx, coord, leaseID, sessionID)
		if err != nil {
			return nil, err
		}
		sessionID = resolvedSessionID
		created, err := coord.CreateEgressTicket(ctx, leaseID, role, sessionID, profile, allow)
		if err != nil {
			return nil, err
		}
		ticket = created.Ticket
		sessionID = created.SessionID
	} else if strings.TrimSpace(sessionID) == "" {
		sessionID = "egress_manual"
	}
	headers, err := bridgeUpgradeTicketHeaders(ctx, coord, ticket)
	if err != nil {
		return nil, err
	}
	ws, resp, err := websocket.Dial(ctx, egressAgentURL(coord.BaseURL, leaseID, role), &websocket.DialOptions{
		HTTPHeader: headers,
	})
	if retryBridgeTicketInAuthorization(resp, err) {
		ws, _, err = websocket.Dial(ctx, egressAgentURL(coord.BaseURL, leaseID, role), &websocket.DialOptions{
			HTTPHeader: bridgeTicketHeaders(coord, ticket),
		})
	} else if err != nil && role == "host" && resp != nil && resp.StatusCode == http.StatusServiceUnavailable &&
		resp.Request != nil && resp.Request.Response == nil {
		retryAfter := coordinatorReadRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		return nil, egressHostUpgradeOverload{err, coordinatorReadBackoff(1, CoordinatorHTTPError{retryAfter: retryAfter})}
	}
	if err != nil {
		return nil, err
	}
	ws.SetReadLimit(egressMaxMessageBytes)
	return &egressBridge{
		ws:          ws,
		sessionID:   sessionID,
		conns:       map[string]net.Conn{},
		hostPending: map[string]context.CancelFunc{},
		clientConns: map[string]*egressClientConn{},
		pending:     map[string]chan egressOpenResult{},
	}, nil
}

func fatalEgressBridgeSetupError(err error) bool {
	var httpErr CoordinatorHTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	switch httpErr.StatusCode {
	case http.StatusForbidden, http.StatusNotFound, http.StatusGone, http.StatusConflict:
		return true
	default:
		return false
	}
}

func replacedEgressSessionClose(err error) bool {
	if websocket.CloseStatus(err) != websocket.StatusServiceRestart {
		return false
	}
	var closeErr websocket.CloseError
	return errors.As(err, &closeErr) && strings.Contains(closeErr.Reason, "replaced by a newer egress")
}

func reusableEgressSessionID(ctx context.Context, coord *CoordinatorClient, leaseID, sessionID string) (string, error) {
	if strings.TrimSpace(sessionID) != "" {
		return strings.TrimSpace(sessionID), nil
	}
	status, err := coord.EgressStatus(ctx, leaseID)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(status.SessionID), nil
}

func (b *egressBridge) serveHost(ctx context.Context, allow []string, upstream *egressUpstreamProxy) error {
	ctx, cancel := context.WithCancel(ctx)
	defer b.close()
	defer cancel()
	for {
		var msg egressProxyMessage
		if err := b.readMessage(ctx, &msg); err != nil {
			return err
		}
		switch msg.Type {
		case "open":
			b.mu.Lock()
			_, pending := b.hostPending[msg.ID]
			_, connected := b.conns[msg.ID]
			if pending || connected {
				b.mu.Unlock()
				_ = b.writeJSON(ctx, egressProxyMessage{Type: "error", ID: msg.ID, Error: "connection already open"})
				continue
			}
			openCtx, cancelOpen := context.WithCancel(ctx)
			b.hostPending[msg.ID] = cancelOpen
			b.mu.Unlock()
			go b.hostOpen(openCtx, ctx, msg, allow, upstream)
		case "data":
			b.writeConn(msg)
		case "close":
			b.closeConn(msg.ID)
		}
	}
}

func (b *egressBridge) hostOpen(ctx, bridgeCtx context.Context, msg egressProxyMessage, allow []string, upstream *egressUpstreamProxy) {
	var conn net.Conn
	var err error
	if !egressHostAllowed(msg.Host, allow) {
		err = errors.New("host not allowed")
	} else if upstream != nil {
		conn, err = upstream.dialPublicHost(ctx, msg.Host, msg.Port)
	} else {
		conn, err = dialPublicEgressHost(ctx, msg.Host, msg.Port)
	}
	b.mu.Lock()
	// A close frame can arrive while DNS, TLS, or CONNECT is pending. Never
	// install the connection after its stream has been canceled.
	if ctx.Err() != nil {
		b.mu.Unlock()
		if conn != nil {
			_ = conn.Close()
		}
		return
	}
	cancelOpen := b.hostPending[msg.ID]
	delete(b.hostPending, msg.ID)
	if err == nil {
		b.conns[msg.ID] = conn
	}
	b.mu.Unlock()
	cancelOpen()
	if err != nil {
		_ = b.writeJSON(bridgeCtx, egressProxyMessage{Type: "error", ID: msg.ID, Error: err.Error()})
		return
	}
	stopCancellation := context.AfterFunc(bridgeCtx, func() { _ = conn.Close() })
	defer stopCancellation()
	if err := b.writeJSON(bridgeCtx, egressProxyMessage{Type: "open_ok", ID: msg.ID}); err != nil {
		b.closeConn(msg.ID)
		return
	}
	b.relayConnToBridge(bridgeCtx, msg.ID, conn)
}

func dialPublicEgressHost(ctx context.Context, host, port string) (net.Conn, error) {
	dialer := &net.Dialer{}
	return dialPublicEgressHostWith(ctx, host, port, net.DefaultResolver.LookupNetIP, dialer.DialContext)
}

func dialPublicEgressHostWith(
	ctx context.Context,
	host, port string,
	lookup func(context.Context, string, string) ([]netip.Addr, error),
	dial func(context.Context, string, string) (net.Conn, error),
) (net.Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, egressDialTimeout)
	defer cancel()
	addresses, port, err := publicEgressDestination(dialCtx, host, port, lookup)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for _, address := range addresses {
		conn, dialErr := dial(dialCtx, "tcp", net.JoinHostPort(address.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	return nil, fmt.Errorf("dial allowed destination: %w", lastErr)
}

func publicEgressDestination(ctx context.Context, host, port string, lookup func(context.Context, string, string) ([]netip.Addr, error)) ([]netip.Addr, string, error) {
	portNumber, err := strconv.Atoi(strings.TrimSpace(port))
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return nil, "", errors.New("invalid destination port")
	}
	addresses, err := resolveEgressHost(ctx, host, lookup)
	if err != nil {
		return nil, "", err
	}
	public := addresses[:0]
	for _, address := range addresses {
		if publicEgressAddress(address) {
			public = append(public, address)
		}
	}
	if len(public) == 0 {
		return nil, "", errors.New("destination did not resolve to a public address")
	}
	return public, strconv.Itoa(portNumber), nil
}

func resolveEgressHost(
	ctx context.Context,
	host string,
	lookup func(context.Context, string, string) ([]netip.Addr, error),
) ([]netip.Addr, error) {
	host = strings.TrimSpace(strings.Trim(host, "[]"))
	if host == "" {
		return nil, errors.New("missing destination host")
	}
	if address, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{address.Unmap()}, nil
	}
	addresses, err := lookup(ctx, "ip", host)
	if err != nil {
		return nil, fmt.Errorf("resolve allowed destination: %w", err)
	}
	seen := make(map[netip.Addr]bool, len(addresses))
	resolved := make([]netip.Addr, 0, len(addresses))
	for _, address := range addresses {
		address = address.Unmap()
		if address.IsValid() && !seen[address] {
			seen[address] = true
			resolved = append(resolved, address)
		}
	}
	if len(resolved) == 0 {
		return nil, errors.New("destination did not resolve to an address")
	}
	return resolved, nil
}

var blockedEgressPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
}

var wellKnownNAT64Prefix = netip.MustParsePrefix("64:ff9b::/96")

func publicEgressAddress(address netip.Addr) bool {
	address = address.Unmap()
	if wellKnownNAT64Prefix.Contains(address) {
		bytes := address.As16()
		return publicEgressAddress(netip.AddrFrom4([4]byte{bytes[12], bytes[13], bytes[14], bytes[15]}))
	}
	if !address.IsValid() || !address.IsGlobalUnicast() || address.IsPrivate() {
		return false
	}
	for _, prefix := range blockedEgressPrefixes {
		if prefix.Contains(address) {
			return false
		}
	}
	return true
}

func (b *egressBridge) serveClient(ctx context.Context, listen string) error {
	defer b.close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := validateEgressListen(listen); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	defer ln.Close()
	errc := make(chan error, 2)
	go func() { errc <- b.clientReadLoop(ctx) }()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				errc <- err
				return
			}
			go b.handleProxyConn(ctx, conn)
		}
	}()
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case err := <-errc:
		return err
	}
}

func (b *egressBridge) clientReadLoop(ctx context.Context) error {
	for {
		var msg egressProxyMessage
		if err := b.readMessage(ctx, &msg); err != nil {
			return err
		}
		switch msg.Type {
		case "open_ok":
			if !b.finishOpen(msg.ID, nil) {
				// Late open_ok for an open we already abandoned (timed out or
				// canceled): the host registered the destination conn and its
				// copy goroutine, so tell it to close, or they leak for the life
				// of the bridge. Async — a synchronous host write here would
				// stall the single read loop (and every stream) on a full socket.
				go b.closeHostConn(msg.ID)
			}
		case "error":
			b.rejectOpen(msg.ID, errors.New(msg.Error))
		case "data":
			b.enqueueClientConn(msg)
		case "close":
			if !b.closeClientConnAfterDrain(msg.ID) {
				b.closeConn(msg.ID)
			}
		}
	}
}

func (b *egressBridge) handleProxyConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	// Header reads precede bridge registration, so close them on transport loss too.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		return
	}
	host, port, err := egressRequestHostPort(req)
	if err != nil {
		_, _ = io.WriteString(conn, "HTTP/1.1 400 Bad Request\r\n\r\n")
		return
	}
	id := newLocalEgressConnID()
	b.registerClientConn(id, conn)
	if err := b.openRemote(ctx, id, host, port); err != nil {
		b.discardClientConn(id)
		_, _ = io.WriteString(conn, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	cleanupBeforeRelay := true
	defer func() {
		if cleanupBeforeRelay {
			b.closeConn(id)
			go b.closeHostConn(id)
		}
	}()
	if req.Method == http.MethodConnect {
		if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\nProxy-Agent: crabbox\r\n\r\n"); err != nil {
			return
		}
	} else {
		var buf bytes.Buffer
		req.RequestURI = ""
		req.URL.Scheme = ""
		req.URL.Host = ""
		if err := req.Write(&buf); err != nil {
			return
		}
		if err := b.writeJSON(ctx, egressProxyMessage{Type: "data", ID: id, Body: base64.StdEncoding.EncodeToString(buf.Bytes())}); err != nil {
			return
		}
	}
	b.markClientConnReady(id)
	if reader.Buffered() > 0 {
		buffered, _ := reader.Peek(reader.Buffered())
		if len(buffered) > 0 {
			_ = b.writeJSON(ctx, egressProxyMessage{Type: "data", ID: id, Body: base64.StdEncoding.EncodeToString(buffered)})
		}
	}
	cleanupBeforeRelay = false
	b.relayConnToBridge(ctx, id, conn)
}

func (b *egressBridge) openRemote(ctx context.Context, id, host, port string) error {
	ch := make(chan egressOpenResult, 1)
	b.mu.Lock()
	b.pending[id] = ch
	b.mu.Unlock()
	if err := b.writeJSON(ctx, egressProxyMessage{Type: "open", ID: id, Host: host, Port: port}); err != nil {
		b.abandonOpen(id)
		return err
	}
	timer := time.NewTimer(egressOpenTimeout)
	defer timer.Stop()
	select {
	case result := <-ch:
		return result.err
	case <-timer.C:
		b.settleAbandonedOpen(id, ch)
		return errors.New("egress open timed out")
	case <-ctx.Done():
		b.settleAbandonedOpen(id, ch)
		return context.Cause(ctx)
	}
}

// settleAbandonedOpen cleans up an open the caller gives up on (timeout/cancel)
// so it does not leak on the long-lived client bridge. If finishOpen won the
// race and already resolved the pending entry, a result is buffered on ch; a
// successful open there means the host opened a destination conn we must tell it
// to close, or it and its copy goroutine leak. A reply that lands after this
// returns is instead handled by clientReadLoop's open_ok branch.
func (b *egressBridge) settleAbandonedOpen(id string, ch chan egressOpenResult) {
	if b.abandonOpen(id) {
		return // we removed the pending entry before any host reply landed
	}
	// finishOpen won the race and will deliver a result on ch. Drain it and, on a
	// successful open, close the orphaned host conn — in the background so the
	// caller (openRemote) returns immediately on cancel and never blocks on the
	// network write.
	go func() {
		if result := <-ch; result.err == nil {
			b.closeHostConn(id)
		}
	}()
}

// closeHostConn tells the host to drop a conn, using a detached, time-bounded
// context so it works even when the caller's context is already canceled. It is
// a synchronous write, so callers that must not block (the single clientReadLoop
// goroutine, or a canceling openRemote) invoke it via `go`.
func (b *egressBridge) closeHostConn(id string) {
	if b.ws == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), egressDialTimeout)
	defer cancel()
	_ = b.writeJSON(ctx, egressProxyMessage{Type: "close", ID: id})
}

// abandonOpen removes the pending entry for id and reports whether it existed
// (false means finishOpen already resolved it and is delivering a result on the
// open's channel).
func (b *egressBridge) abandonOpen(id string) bool {
	b.mu.Lock()
	_, ok := b.pending[id]
	delete(b.pending, id)
	b.mu.Unlock()
	return ok
}

// finishOpen resolves a pending open with the given result and reports whether a
// pending open existed. false means the open was already abandoned (timed out or
// canceled), so the caller can tell the host to close the orphaned conn.
func (b *egressBridge) finishOpen(id string, err error) bool {
	b.mu.Lock()
	ch := b.pending[id]
	delete(b.pending, id)
	b.mu.Unlock()
	if ch != nil {
		ch <- egressOpenResult{err: err}
		return true
	}
	return false
}

// rejectOpen leaves the local proxy socket owned by handleProxyConn long
// enough to return its HTTP 502 response.
func (b *egressBridge) rejectOpen(id string, err error) {
	b.discardClientConn(id)
	b.finishOpen(id, err)
}

func (b *egressBridge) relayConnToBridge(ctx context.Context, id string, conn net.Conn) {
	defer b.closeConn(id)
	defer b.closeHostConn(id)
	buf := make([]byte, egressCopyChunkBytes)
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			if writeErr := b.writeJSON(ctx, egressProxyMessage{
				Type: "data",
				ID:   id,
				Body: base64.StdEncoding.EncodeToString(buf[:n]),
			}); writeErr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (b *egressBridge) writeConn(msg egressProxyMessage) {
	data, err := base64.StdEncoding.DecodeString(msg.Body)
	if err != nil {
		return
	}
	b.mu.Lock()
	conn := b.conns[msg.ID]
	b.mu.Unlock()
	if conn != nil {
		_, _ = conn.Write(data)
	}
}

func (b *egressBridge) registerClientConn(id string, conn net.Conn) {
	b.mu.Lock()
	if b.clientConns == nil {
		b.clientConns = map[string]*egressClientConn{}
	}
	b.clientConns[id] = &egressClientConn{conn: conn}
	b.mu.Unlock()
}

// enqueueClientConn keeps the shared WebSocket reader independent of local
// socket speed. Each client stream gets an ordered, bounded queue; a stream
// that cannot keep up is closed without stalling unrelated streams.
func (b *egressBridge) enqueueClientConn(msg egressProxyMessage) {
	data, err := base64.StdEncoding.DecodeString(msg.Body)
	if err != nil {
		return
	}
	b.mu.Lock()
	client := b.clientConns[msg.ID]
	if client == nil {
		b.mu.Unlock()
		return
	}
	if len(data) > egressClientQueueBytes-client.queuedBytes {
		delete(b.clientConns, msg.ID)
		b.mu.Unlock()
		_ = client.conn.Close()
		go b.closeHostConn(msg.ID)
		return
	}
	client.queue = append(client.queue, data)
	client.queuedBytes += len(data)
	startDrain := client.ready && !client.draining
	if startDrain {
		client.draining = true
	}
	b.mu.Unlock()
	if startDrain {
		go b.drainClientConn(msg.ID, client)
	}
}

func (b *egressBridge) markClientConnReady(id string) {
	b.mu.Lock()
	client := b.clientConns[id]
	if client == nil {
		b.mu.Unlock()
		return
	}
	client.ready = true
	startDrain := len(client.queue) > 0 && !client.draining
	closeNow := client.closeAfterDrain && len(client.queue) == 0 && !client.draining
	if closeNow {
		delete(b.clientConns, id)
	}
	if startDrain {
		client.draining = true
	}
	b.mu.Unlock()
	if closeNow {
		_ = client.conn.Close()
		return
	}
	if startDrain {
		go b.drainClientConn(id, client)
	}
}

func (b *egressBridge) drainClientConn(id string, client *egressClientConn) {
	for {
		b.mu.Lock()
		if b.clientConns[id] != client || len(client.queue) == 0 {
			closeNow := false
			if b.clientConns[id] == client {
				client.draining = false
				if client.closeAfterDrain {
					delete(b.clientConns, id)
					closeNow = true
				}
			}
			b.mu.Unlock()
			if closeNow {
				_ = client.conn.Close()
			}
			return
		}
		data := client.queue[0]
		client.queue[0] = nil
		client.queue = client.queue[1:]
		client.queuedBytes -= len(data)
		b.mu.Unlock()

		if err := writeFull(client.conn, data); err != nil {
			b.failClientConn(id, client)
			return
		}
	}
}

// closeClientConnAfterDrain preserves WebSocket frame order: a terminal close
// is applied only after all preceding data frames reach the local socket.
func (b *egressBridge) closeClientConnAfterDrain(id string) bool {
	b.mu.Lock()
	client := b.clientConns[id]
	if client == nil {
		b.mu.Unlock()
		return false
	}
	client.closeAfterDrain = true
	closeNow := client.ready && len(client.queue) == 0 && !client.draining
	if closeNow {
		delete(b.clientConns, id)
	}
	b.mu.Unlock()
	if closeNow {
		_ = client.conn.Close()
	}
	return true
}

func writeFull(conn net.Conn, data []byte) error {
	for len(data) > 0 {
		n, err := conn.Write(data)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrNoProgress
		}
		data = data[n:]
	}
	return nil
}

func (b *egressBridge) failClientConn(id string, client *egressClientConn) {
	b.mu.Lock()
	if b.clientConns[id] != client {
		b.mu.Unlock()
		return
	}
	delete(b.clientConns, id)
	b.mu.Unlock()
	_ = client.conn.Close()
	go b.closeHostConn(id)
}

func (b *egressBridge) discardClientConn(id string) {
	b.mu.Lock()
	delete(b.clientConns, id)
	b.mu.Unlock()
}

func (b *egressBridge) closeConn(id string) {
	b.mu.Lock()
	conn := b.conns[id]
	client := b.clientConns[id]
	pending := b.pending[id]
	if cancel := b.hostPending[id]; cancel != nil {
		cancel()
		delete(b.hostPending, id)
	}
	delete(b.conns, id)
	delete(b.clientConns, id)
	delete(b.pending, id)
	b.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
	if client != nil {
		_ = client.conn.Close()
	}
	if pending != nil {
		pending <- egressOpenResult{err: errors.New("egress connection closed")}
	}
}

func (b *egressBridge) readMessage(ctx context.Context, msg *egressProxyMessage) error {
	_, data, err := b.ws.Read(ctx)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, msg)
}

func (b *egressBridge) writeJSON(ctx context.Context, msg egressProxyMessage) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	return b.ws.Write(ctx, websocket.MessageText, data)
}

func (b *egressBridge) close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	var closeConns []net.Conn
	for id, cancel := range b.hostPending {
		cancel()
		delete(b.hostPending, id)
	}
	for id, conn := range b.conns {
		closeConns = append(closeConns, conn)
		delete(b.conns, id)
	}
	for id, client := range b.clientConns {
		closeConns = append(closeConns, client.conn)
		delete(b.clientConns, id)
	}
	for id, ch := range b.pending {
		ch <- egressOpenResult{err: errors.New("egress bridge stopped")}
		delete(b.pending, id)
	}
	b.mu.Unlock()
	for _, conn := range closeConns {
		_ = conn.Close()
	}
	if b.ws != nil {
		_ = b.ws.Close(websocket.StatusNormalClosure, "egress stopped")
	}
}

func egressRequestHostPort(req *http.Request) (string, string, error) {
	hostport := req.Host
	if req.URL != nil && req.URL.Host != "" {
		hostport = req.URL.Host
	}
	if hostport == "" {
		return "", "", errors.New("missing host")
	}
	host, port, err := net.SplitHostPort(hostport)
	if err == nil {
		return strings.ToLower(strings.Trim(host, "[]")), port, nil
	}
	host = strings.ToLower(strings.Trim(hostport, "[]"))
	if req.Method == http.MethodConnect {
		return "", "", fmt.Errorf("CONNECT target must include port: %s", hostport)
	}
	if req.URL != nil && req.URL.Scheme == "https" {
		return host, "443", nil
	}
	return host, "80", nil
}

func egressAllowlist(profile string, explicit []string) []string {
	out := sanitizeEgressAllowlist(explicit)
	switch strings.ToLower(strings.TrimSpace(profile)) {
	case "discord":
		out = append(out, "discord.com", "*.discord.com", "discordcdn.com", "*.discordcdn.com", "hcaptcha.com", "*.hcaptcha.com")
	case "slack":
		out = append(out, "slack.com", "*.slack.com", "slack-edge.com", "*.slack-edge.com")
	}
	return sanitizeEgressAllowlist(out)
}

func sanitizeEgressAllowlist(values []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, value := range values {
		normalized := strings.ToLower(strings.TrimSpace(value))
		if normalized == "" || normalized == "*" || seen[normalized] {
			continue
		}
		seen[normalized] = true
		out = append(out, normalized)
	}
	return out
}

func egressHostAllowed(host string, allow []string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return false
	}
	for _, pattern := range allow {
		pattern = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(pattern)), ".")
		switch {
		case pattern == "*":
			return true
		case strings.HasPrefix(pattern, "*."):
			suffix := strings.TrimPrefix(pattern, "*.")
			if host == suffix || strings.HasSuffix(host, "."+suffix) {
				return true
			}
		case host == pattern:
			return true
		}
	}
	return false
}

func validateEgressListen(listen string) error {
	host, port, err := net.SplitHostPort(strings.TrimSpace(listen))
	if err != nil || strings.TrimSpace(port) == "" {
		return Exit(2, "invalid egress listen address %q; use 127.0.0.1:<port>", listen)
	}
	host = strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]")
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return Exit(2, "egress listen address must be loopback-only; use 127.0.0.1:<port>")
	}
	return nil
}

func splitCSV(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if normalized := strings.TrimSpace(part); normalized != "" {
			out = append(out, normalized)
		}
	}
	return out
}

func egressCoordinatorNeedsAccess(access AccessConfig) bool {
	return strings.TrimSpace(access.ClientID) != "" ||
		strings.TrimSpace(access.ClientSecret) != "" ||
		strings.TrimSpace(access.Token) != ""
}

func egressStartCoordinatorConfig(cfg Config, coordinatorURL string) (Config, error) {
	if override := strings.TrimSpace(coordinatorURL); override != "" {
		cfg.Coordinator = strings.TrimRight(override, "/")
		markCoordinatorDestinationExplicit(&cfg)
		cfg.Access = AccessConfig{}
		return cfg, nil
	}
	if egressCoordinatorNeedsAccess(cfg.Access) {
		return cfg, Exit(2, "egress start cannot install a remote client when coordinator Access credentials are configured; use --coordinator with a public coordinator route or run egress client manually with safe credentials")
	}
	return cfg, nil
}

func egressAgentURL(base, leaseID, role string) string {
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/v1/leases/" + url.PathEscape(leaseID) + "/egress/" + role
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func newLocalEgressSessionID() string {
	return "egress_" + strconv.FormatInt(time.Now().UnixNano(), 36)
}

// localEgressConnSeq numbers the connections this process opens through a
// bridge. Both bridge ends key per-connection state by the resulting ID, so it
// must never repeat while connections are accepted concurrently.
var localEgressConnSeq atomic.Uint64

// newLocalEgressConnID returns a connection ID unique within this process: a
// monotonic sequence number keeps concurrent accepts distinct, and random bytes
// keep IDs from a restarted client distinct from ones a host may still hold.
func newLocalEgressConnID() string {
	var nonce [6]byte
	_, _ = rand.Read(nonce[:])
	return "conn_" + strconv.FormatUint(localEgressConnSeq.Add(1), 36) + "_" + hex.EncodeToString(nonce[:])
}

func remoteEgressClientCommand(coordinatorURL, leaseID, sessionID, listen string, recoverRun bool) string {
	args := []string{
		egressRemoteBinary,
		"egress",
		"client",
		egressTicketStdinArg,
	}
	if recoverRun {
		args = append(args, egressRunClientArg)
	}
	args = append(args,
		"--coordinator", coordinatorURL,
		"--id", leaseID,
		"--session", sessionID,
		"--listen", listen,
	)
	var b strings.Builder
	b.WriteString(remoteStopEgressClientCommand() + "\n")
	// Stay foreground until Go has consumed SSH input and handed it to the
	// detached client. sshd may discard undelivered input when its child exits.
	b.WriteString("nohup ")
	for i, arg := range args {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(shellQuote(arg))
	}
	b.WriteString(" >" + shellQuote(egressRemoteLog) + " 2>&1\n")
	return b.String()
}

func remoteStopEgressClientCommand() string {
	return "pkill -f '[c]rabbox-egress-client egress client' >/dev/null 2>&1 || true"
}

func remoteStopEgressClientSessionCommand(leaseID, sessionID string) string {
	args := []string{egressRemoteBinary, "egress", "client", egressStopSessionArg, "--id", leaseID, "--session", sessionID}
	for i, arg := range args {
		args[i] = shellQuote(arg)
	}
	return strings.Join(args, " ")
}

func stopRemoteEgressClientSession(ctx context.Context, target SSHTarget, leaseID, sessionID string) error {
	output, err := runSSHCombinedOutputLimit(ctx, target, remoteStopEgressClientSessionCommand(leaseID, sessionID), 8*1024)
	if err != nil {
		return Exit(5, "stop remote egress session %s: %v\n%s", sessionID, err, output)
	}
	return nil
}

// Bootstrap holds the worker's lease lock through child publication. Stop
// closes admission under that same lock before inspecting any processes.
func lockEgressClientSession(ctx context.Context, leaseID, sessionID string) (string, func(), error) {
	lockID := "client-" + leaseID
	_, pidPath, err := egressDaemonPaths(lockID)
	if err != nil {
		return "", nil, err
	}
	unlock, err := acquireEgressDaemonLock(ctx, lockID)
	return fmt.Sprintf("%s.session-%x.stopped", pidPath, sha256.Sum256([]byte(sessionID))), unlock, err
}

func admitEgressClientSession(ctx context.Context, leaseID, sessionID string) (func(), error) {
	stopPath, unlock, err := lockEgressClientSession(ctx, leaseID, sessionID)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(stopPath); err == nil {
		unlock()
		return nil, Exit(5, "egress client session was stopped")
	} else if !os.IsNotExist(err) {
		unlock()
		return nil, Exit(5, "inspect egress client session admission: %v", err)
	}
	if err := ctx.Err(); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

func stopEgressClientSessionAdmission(stopPath string) error {
	file, err := os.OpenFile(stopPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if os.IsExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("close egress client session admission: %w", err)
	}
	return file.Close()
}

func egressClientSessionArgsMatch(args []string, leaseID, sessionID string) bool {
	if len(args) < 4 || args[1] != "egress" || args[2] != "client" || args[3] == egressStopSessionArg {
		return false
	}
	if args[3] == egressReticketArg {
		return len(args) == 6 && args[4] == leaseID && args[5] == sessionID
	}
	if args[3] == egressTicketChildArg || args[3] == egressTicketStdinArg {
		args = args[4:]
		if len(args) > 0 && args[0] == egressRunClientArg {
			args = args[1:]
		}
	} else {
		args = args[3:]
	}
	fs := newFlagSet("egress client process", io.Discard)
	options := registerEgressClientFlags(fs, Config{})
	if err := fs.Parse(args); err != nil {
		return false
	}
	setIDFromFirstArg(fs, options.id)
	return *options.id == leaseID && *options.sessionID == sessionID
}

func waitRemoteEgressClient(ctx context.Context, target SSHTarget, listen string) error {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return Exit(2, "invalid egress listen address %q", listen)
	}
	deadline := time.Now().Add(egressRemoteReadyWait)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if runSSHQuiet(ctx, target, egressRemoteProbeCommand(host, port)) == nil {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return Exit(5, "remote egress client did not listen on %s; inspect %s", listen, egressRemoteLog)
}

func egressRemoteProbeCommand(host, port string) string {
	return "if command -v nc >/dev/null 2>&1; then nc -z " + shellQuote(host) + " " + shellQuote(port) + " >/dev/null 2>&1; else timeout 1 bash -lc " + shellQuote("</dev/tcp/"+host+"/"+port) + " >/dev/null 2>&1; fi"
}

// acquireEgressDaemonLock serializes every local egress daemon lifecycle
// operation for a lease. It is keyed on the egress pid path, so it does not
// contend with the WebVNC daemon lock for the same lease.
func acquireEgressDaemonLock(ctx context.Context, leaseID string) (func(), error) {
	_, pidPath, err := egressDaemonPaths(leaseID)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(pidPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	return acquireDaemonFileLock(ctx, pidPath+".lock")
}

func acquireEgressDaemonLocks(ctx context.Context, leaseIDs ...string) (func(), error) {
	unique := map[string]bool{}
	ids := make([]string, 0, len(leaseIDs))
	for _, leaseID := range leaseIDs {
		leaseID = strings.TrimSpace(leaseID)
		if leaseID == "" || unique[leaseID] {
			continue
		}
		unique[leaseID] = true
		ids = append(ids, leaseID)
	}
	sort.Strings(ids)
	unlocks := make([]func(), 0, len(ids))
	for _, leaseID := range ids {
		unlock, err := acquireEgressDaemonLock(ctx, leaseID)
		if err != nil {
			for i := len(unlocks) - 1; i >= 0; i-- {
				unlocks[i]()
			}
			return nil, err
		}
		unlocks = append(unlocks, unlock)
	}
	return func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}, nil
}

func (a App) startEgressHostDaemon(ctx context.Context, leaseID string, args, childEnvDenylist []string) error {
	unlock, err := acquireEgressDaemonLock(ctx, leaseID)
	if err != nil {
		return Exit(2, "acquire egress daemon lock: %v", err)
	}
	defer unlock()
	return a.startEgressHostDaemonLocked(leaseID, args, childEnvDenylist)
}

func (a App) startEgressHostDaemonLocked(leaseID string, args, childEnvDenylist []string) error {
	exe, err := os.Executable()
	if err != nil {
		return Exit(2, "resolve crabbox executable: %v", err)
	}
	if stopped, err := a.stopEgressHostDaemonLocked(leaseID); err != nil {
		return err
	} else if stopped {
		fmt.Fprintln(a.Stdout, "egress host daemon: replacing previous daemon")
	}
	logPath, pidPath, err := egressDaemonPaths(leaseID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return Exit(2, "create egress daemon directory: %v", err)
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return Exit(2, "open egress daemon log: %v", err)
	}
	childArgs := append([]string{"egress"}, args...)
	cmd := egressDaemonSupervisorCommand(exe, childArgs, childEnvDenylist)
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	configureDaemonCommand(cmd)
	if err := cmd.Start(); err != nil {
		return errors.Join(Exit(5, "start egress daemon: %v", err), logFile.Close())
	}
	pid := cmd.Process.Pid
	if err := os.WriteFile(pidPath, []byte(fmt.Sprintf("%d\n", pid)), 0o600); err != nil {
		_ = cmd.Process.Kill()
		return errors.Join(Exit(2, "write egress daemon pid: %v", err), logFile.Close())
	}
	if err := cmd.Process.Release(); err != nil {
		return errors.Join(Exit(5, "release egress daemon process: %v", err), logFile.Close())
	}
	if err := logFile.Close(); err != nil {
		return Exit(2, "close egress daemon log: %v", err)
	}
	fmt.Fprintf(a.Stdout, "egress host daemon: pid=%d log=%s\n", pid, logPath)
	return nil
}

func egressDaemonSupervisorCommand(exe string, args, childEnvDenylist []string) *exec.Cmd {
	cmd := exec.Command("sh", "-c", egressDaemonSupervisorScript(exe, args))
	if len(childEnvDenylist) > 0 {
		cmd.Env = childEnvironmentWithout(os.Environ(), childEnvDenylist...)
	}
	return cmd
}

func (a App) stopEgressHostDaemon(ctx context.Context, leaseID string) (bool, error) {
	unlock, err := acquireEgressDaemonLock(ctx, leaseID)
	if err != nil {
		return false, Exit(2, "acquire egress daemon lock: %v", err)
	}
	defer unlock()
	return a.stopEgressHostDaemonLocked(leaseID)
}

func (a App) stopEgressHostDaemonLocked(leaseID string) (bool, error) {
	_, pidPath, err := egressDaemonPaths(leaseID)
	if err != nil {
		return false, err
	}
	pid, err := readWebVNCDaemonPID(pidPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	command, alive := LocalProcessCommand(pid)
	if !alive {
		_ = os.Remove(pidPath)
		fmt.Fprintf(a.Stdout, "egress host daemon: removed stale pid=%d\n", pid)
		return true, nil
	}
	if !isEgressDaemonCommand(command) {
		return false, Exit(5, "refusing to stop pid %d; command does not look like crabbox egress: %s", pid, strings.TrimSpace(command))
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		return false, Exit(5, "find egress daemon pid %d: %v", pid, err)
	}
	if err := stopDaemonProcess(process, pid); err != nil {
		return false, Exit(5, "stop egress daemon pid %d: %v", pid, err)
	}
	_ = os.Remove(pidPath)
	fmt.Fprintf(a.Stdout, "egress host daemon: stopped pid=%d\n", pid)
	return true, nil
}

func (a App) cleanupMediatedEgressRemoteBestEffort(ctx context.Context, lease LeaseTarget) {
	if !supportsRemoteEgressClientCleanup(lease.SSH) {
		return
	}
	// Best-effort guest cleanup must leave the caller's budget for provider release,
	// including when provisioning never made SSH reachable.
	cleanupCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := runSSHQuiet(cleanupCtx, lease.SSH, remoteStopEgressClientCommand()); err != nil {
		fmt.Fprintf(a.Stderr, "warning: egress remote client cleanup failed for %s: %v\n", lease.LeaseID, err)
	}
}

func supportsRemoteEgressClientCleanup(target SSHTarget) bool {
	return target.Host != "" && (target.TargetOS == "" || target.TargetOS == targetLinux)
}

func isEgressDaemonCommand(command string) bool {
	command = strings.ToLower(command)
	return strings.Contains(command, "crabbox") && strings.Contains(command, "egress")
}

func egressDaemonSupervisorScript(exe string, args []string) string {
	argv := make([]string, 0, len(args)+1)
	argv = append(argv, shellQuote(exe))
	for _, arg := range args {
		argv = append(argv, shellQuote(arg))
	}
	return "set -u\n" +
		"echo 'egress daemon supervisor: starting'\n" +
		"while :; do\n" +
		"  " + strings.Join(argv, " ") + "\n" +
		"  code=$?\n" +
		"  if [ \"$code\" = " + strconv.Itoa(egressDaemonFatalCode) + " ]; then\n" +
		"    echo \"egress daemon supervisor: child exited fatal code=$code; stopping\"\n" +
		"    exit \"$code\"\n" +
		"  fi\n" +
		"  echo \"egress daemon supervisor: child exited code=$code; restarting in 1s\"\n" +
		"  sleep " + strconv.Itoa(int(egressDaemonRestartWait/time.Second)) + "\n" +
		"done\n"
}

func egressDaemonPaths(leaseID string) (string, string, error) {
	dir, err := CrabboxStateDir()
	if err != nil {
		return "", "", err
	}
	bridgeDir := filepath.Join(dir, "egress")
	name := safeWebVNCDaemonName(leaseID)
	return filepath.Join(bridgeDir, name+".log"), filepath.Join(bridgeDir, name+".pid"), nil
}
