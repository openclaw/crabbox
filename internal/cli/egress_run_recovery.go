package cli

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"nhooyr.io/websocket"
)

const (
	egressRunClientArg     = "--internal-run-recovery"
	egressReticketArg      = "--internal-run-ticket"
	egressRunReconnectWait = 30 * time.Second
)

// The broker also sends this peer-disconnect frame for scoped Stop. It only
// permits trying the guarded handoff, never starting another client.
func runDisconnectReason(err error, peerRole string) string {
	var ce websocket.CloseError
	if errors.As(err, &ce) {
		if ce.Code == websocket.StatusTryAgainLater {
			return "service overloaded"
		}
		if ce.Code == websocket.StatusInternalError && ce.Reason == "egress "+peerRole+" disconnected" {
			return "peer disconnected"
		}
		return ""
	}
	// Reuse the platform-specific transport classification; never log raw frames.
	switch reason := coordinatorReadRetryReason(err); reason {
	case "connection_reset", "timeout":
		return reason
	}
	return ""
}

func (a App) reconnectRunEgress(ctx context.Context, coord *CoordinatorClient, target SSHTarget, leaseID, sessionID, profile string, allow []string) (*egressBridge, error) {
	// Wait for the broker to observe both disconnects. Minting into a
	// different or still-connected session would be a cutover, not repair.
	for {
		var status CoordinatorEgressStatus
		err := retryCoordinatorRequest(ctx, coordinatorReadAttempts, coordinatorControlTimeout, func(ctx context.Context) error {
			var err error
			status, err = coord.EgressStatus(ctx, leaseID)
			return err
		}, func(attempt int, err error) (time.Duration, bool) {
			if coordinatorTransientUnavailableReason(err) == "" {
				return 0, false
			}
			return coordinatorReadDelay(attempt, err), true
		})
		if err != nil {
			// A broken transport can return at any point in the original host window.
			reason := coordinatorReadRetryReason(err)
			if ctx.Err() != nil || (reason != "connection_reset" && reason != "timeout") {
				return nil, fmt.Errorf("read original egress session status: %w", err)
			}
		} else if !status.Active || status.LeaseID != leaseID || status.SessionID != sessionID || status.HostConnected == nil || status.ClientConnected == nil {
			return nil, errors.New("original egress session unavailable")
		} else if !*status.HostConnected && !*status.ClientConnected {
			break
		}
		if err := sleepContext(ctx, 250*time.Millisecond); err != nil {
			return nil, fmt.Errorf("wait for original egress session status: %w", err)
		}
	}
	ticket, err := coord.CreateEgressTicket(ctx, leaseID, "client", sessionID, profile, allow)
	if err != nil {
		return nil, fmt.Errorf("create recovery client ticket: %w", err)
	}
	// Attach the host before handing off the client ticket, but do not serve
	// it until delivery succeeds. The broker closes an attached host when its
	// client goes away; it cannot notify a host that attaches after Stop.
	bridge, err := a.connectEgressHost(ctx, coord, leaseID, "", sessionID, profile, allow)
	if err != nil {
		return nil, fmt.Errorf("attach recovery host: %w", err)
	}
	remote := shellQuote(egressRemoteBinary) + " egress client " + egressReticketArg + " " + shellQuote(leaseID) + " " + shellQuote(sessionID)
	if err := runSSHInputQuiet(ctx, target, remote, ticket.Ticket); err != nil {
		bridge.close()
		return nil, fmt.Errorf("existing egress client did not reconnect: %w", err)
	}
	return bridge, nil
}

// The stop lock's private directory scopes the socket to the trusted lease
// user. Its name selects the job, not a PID; a same-UID process can bind it.
func runClientTicketPath(lease, session string) (string, error) {
	dir, err := CrabboxStateDir()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(lease + "\x00" + session))
	return filepath.Join(dir, "egress", fmt.Sprintf("r-%x", sum[:12])), nil
}

func (a App) serveRecoverableRunClient(ctx context.Context, coord *CoordinatorClient, lease, session, listen string, b *egressBridge) error {
	for {
		err := b.serveClient(ctx, listen)
		reason := runDisconnectReason(err, "host")
		if ctx.Err() != nil || reason == "" {
			return egressServeError(err)
		}
		fmt.Fprintf(a.Stderr, "egress client lost bridge (%s); waiting for original host\n", reason)
		b, err = receiveRunClientTicket(ctx, coord, lease, session)
		if err != nil {
			return err
		}
	}
}

func receiveRunClientTicket(ctx context.Context, coord *CoordinatorClient, lease, session string) (*egressBridge, error) {
	path, err := runClientTicketPath(lease, session)
	if err != nil {
		return nil, err
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	defer ln.Close()
	stop := context.AfterFunc(ctx, func() { _ = ln.Close() })
	defer stop()
	conn, err := ln.AcceptUnix()
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	// Scoped Stop or lease teardown owns the idle listener. Start the short
	// exchange deadline only when the host actually reaches this helper.
	ctx, cancel := context.WithTimeout(ctx, egressRunReconnectWait)
	defer cancel()
	stopRead := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopRead()
	ticket, err := readEgressTicketStdin(struct{ io.Reader }{conn})
	if err != nil {
		return nil, fmt.Errorf("read recovery client ticket: %w", err)
	}
	bridge, err := connectEgressBridge(ctx, coord, lease, "client", ticket, session, "", nil)
	if err != nil {
		return nil, fmt.Errorf("redeem recovery client ticket: %w", err)
	}
	if _, err = conn.Write([]byte{1}); err != nil {
		bridge.close()
		return nil, err
	}
	return bridge, nil
}

func deliverRunClientTicket(ctx context.Context, lease, session string, input io.Reader) error {
	ticket, err := readEgressTicketStdin(input)
	if err != nil {
		return err
	}
	path, err := runClientTicketPath(lease, session)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, egressRunReconnectWait)
	defer cancel()
	// A delivery arriving after Stop must not wait for a vanished listener.
	// Release the lock before dialing: this process is already visible to the
	// scoped process scan, so a concurrent Stop can now terminate it.
	unlock, err := admitEgressClientSession(ctx, lease, session)
	if err != nil {
		return err
	}
	unlock()
	// The two WebSockets observe loss independently. Wait for the job socket;
	// never relaunch a helper or retry a ticket write.
	for {
		conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
		if err != nil {
			if (errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)) && sleepContext(ctx, 100*time.Millisecond) == nil {
				continue
			}
			return errors.New("existing egress client unavailable")
		}
		defer conn.Close()
		stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
		defer stop()
		if _, err = io.WriteString(conn, ticket); err != nil {
			return errors.New("send egress client ticket failed")
		}
		if err = conn.(*net.UnixConn).CloseWrite(); err != nil {
			return errors.New("finish egress client ticket failed")
		}
		var ack [1]byte
		if _, err = io.ReadFull(conn, ack[:]); err != nil || ack[0] != 1 {
			return errors.New("egress client did not accept ticket")
		}
		return nil
	}
}
