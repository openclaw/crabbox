package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"nhooyr.io/websocket"
)

const coordinatorControlDialTimeout = 1500 * time.Millisecond
const coordinatorControlRunEventLimit = 100

type coordinatorControlConn struct {
	conn *websocket.Conn
}

type coordinatorControlMessage struct {
	ExtendWhileRunning bool                  `json:"extendWhileRunning,omitempty"`
	Type               string                `json:"type"`
	Protocol           int                   `json:"protocol,omitempty"`
	ClientID           string                `json:"clientID,omitempty"`
	RunID              string                `json:"runID,omitempty"`
	Events             []CoordinatorRunEvent `json:"events,omitempty"`
	NextSeq            int                   `json:"nextSeq,omitempty"`
	LeaseID            string                `json:"leaseID,omitempty"`
	ExpectedProvider   string                `json:"expectedProvider,omitempty"`
	OK                 bool                  `json:"ok,omitempty"`
	ExpiresAt          string                `json:"expiresAt,omitempty"`
	PolicyNotice       string                `json:"policyNotice,omitempty"`
	Code               string                `json:"code,omitempty"`
	Message            string                `json:"message,omitempty"`
	Error              string                `json:"error,omitempty"`
	IdleTimeoutSeconds int                   `json:"idleTimeoutSeconds,omitempty"`
	Telemetry          *LeaseTelemetry       `json:"telemetry,omitempty"`
}

func dialCoordinatorControl(ctx context.Context, coord *CoordinatorClient) (*coordinatorControlConn, error) {
	endpoint, err := coordinatorControlURL(coord.BaseURL)
	if err != nil {
		return nil, err
	}
	headers := http.Header{}
	if err := coord.addRequestHeaders(ctx, headers); err != nil {
		return nil, err
	}
	opts := &websocket.DialOptions{
		HTTPHeader: headers,
		HTTPClient: coord.secureHTTPClient(),
	}
	dialCtx, cancel := context.WithTimeout(ctx, coordinatorControlDialTimeout)
	defer cancel()
	conn, resp, err := websocket.Dial(dialCtx, endpoint, opts)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, HTTPRequestError("coordinator control", err)
	}
	return &coordinatorControlConn{conn: conn}, nil
}

func coordinatorControlURL(baseURL string) (string, error) {
	base, err := url.Parse(baseURL)
	if err != nil {
		return "", HTTPRequestError("coordinator control", err)
	}
	switch base.Scheme {
	case "http":
		base.Scheme = "ws"
	case "https":
		base.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("unsupported coordinator scheme %q", base.Scheme)
	}
	base.Path = strings.TrimRight(base.Path, "/") + "/v1/control"
	base.RawQuery = ""
	base.Fragment = ""
	return base.String(), nil
}

func (c *coordinatorControlConn) close() {
	if c == nil || c.conn == nil {
		return
	}
	// Control has no terminal message to flush. Join local I/O without making
	// a finished or canceled owner wait for the peer's close handshake.
	_ = c.conn.CloseNow()
}

func (c *coordinatorControlConn) write(ctx context.Context, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return c.conn.Write(ctx, websocket.MessageText, data)
}

func (c *coordinatorControlConn) read(ctx context.Context) (coordinatorControlMessage, error) {
	typ, data, err := c.conn.Read(ctx)
	if err != nil {
		return coordinatorControlMessage{}, err
	}
	if typ != websocket.MessageText {
		return coordinatorControlMessage{}, fmt.Errorf("control websocket sent non-text frame")
	}
	var msg coordinatorControlMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		return coordinatorControlMessage{}, err
	}
	return msg, nil
}

func (r *attachReplay) followRunControlWebSocket(ctx context.Context, coord *CoordinatorClient, runID string, poll time.Duration) error {
	control, err := dialCoordinatorControl(ctx, coord)
	if err != nil {
		return ctx.Err()
	}
	defer control.close()
	if !subscribeRunControl(ctx, control, runID, r.after) {
		return ctx.Err()
	}
	for {
		readCtx, readCancel := context.WithTimeout(ctx, poll)
		msg, err := control.read(readCtx)
		readCancel()
		if err != nil {
			// A read deadline also closes the socket. Resume over HTTP unless
			// the caller canceled the entire operation.
			return ctx.Err()
		}
		switch msg.Type {
		case "error":
			return nil
		case "run_events":
			before := r.after
			if err := r.writeEvents(msg.Events); err != nil {
				if errors.Is(err, errAttachGap) {
					// A live push can overtake the next replay page.
					return nil
				}
				return err
			}
			ackCtx, ackCancel := context.WithTimeout(ctx, 2*time.Second)
			err = control.write(ackCtx, map[string]any{
				"type":  "ack",
				"runID": runID,
				"seq":   r.after,
			})
			ackCancel()
			if err != nil {
				return ctx.Err()
			}
			if len(msg.Events) >= coordinatorControlRunEventLimit {
				if r.after == before || !subscribeRunControl(ctx, control, runID, r.after) {
					return ctx.Err()
				}
			}
		}
	}
}

func subscribeRunControl(ctx context.Context, control *coordinatorControlConn, runID string, after int) bool {
	writeCtx, writeCancel := context.WithTimeout(ctx, 5*time.Second)
	err := control.write(writeCtx, map[string]any{
		"type":  "subscribe_run",
		"runID": runID,
		"after": after,
		"limit": coordinatorControlRunEventLimit,
	})
	writeCancel()
	return err == nil
}

func (c *coordinatorControlConn) heartbeat(ctx context.Context, leaseID, expectedProvider string, idleTimeout *time.Duration, telemetry *LeaseTelemetry, extendWhileRunning ...bool) (string, error) {
	payload := coordinatorControlMessage{
		ExtendWhileRunning: len(extendWhileRunning) > 0 && extendWhileRunning[0],
		Type:               "heartbeat",
		LeaseID:            leaseID,
		ExpectedProvider:   expectedProvider,
		Telemetry:          telemetry,
	}
	if idleTimeout != nil && *idleTimeout > 0 {
		payload.IdleTimeoutSeconds = int(idleTimeout.Seconds())
	}
	if err := c.write(ctx, payload); err != nil {
		return "", err
	}
	for {
		msg, err := c.read(ctx)
		if err != nil {
			return "", err
		}
		if msg.Type != "heartbeat" {
			continue
		}
		if !msg.OK {
			if msg.Error != "" {
				return "", fmt.Errorf("control heartbeat failed: %s", msg.Error)
			}
			return "", fmt.Errorf("control heartbeat failed")
		}
		return msg.PolicyNotice, nil
	}
}
