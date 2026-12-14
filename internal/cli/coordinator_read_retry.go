package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	coordinatorReadBudget     = time.Minute
	coordinatorReadAttempts   = 5
	coordinatorReadBackoffCap = 8 * time.Second
)

type coordinatorPollReadsKey struct{}

// Only GETs inherit this policy. The wait owner supplies the deadline;
// mutations reached through the same context retain their replay contracts.
func withCoordinatorPollReads(ctx context.Context) context.Context {
	if _, bounded := ctx.Deadline(); !bounded {
		return ctx
	}
	return context.WithValue(ctx, coordinatorPollReadsKey{}, true)
}

func coordinatorPollReads(ctx context.Context) bool {
	poll, _ := ctx.Value(coordinatorPollReadsKey{}).(bool)
	return poll
}

// Opt in only read-only operations; mutations retain their own replay contracts.
func (c *CoordinatorClient) doRead(ctx context.Context, path string, out any) error {
	poll := coordinatorPollReads(ctx)
	if !poll {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, coordinatorReadBudget)
		defer cancel()
	}
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		// A failed log-body read must not prepend a partial response to its retry.
		if attempt > 1 {
			if buffer, ok := out.(*bytes.Buffer); ok {
				buffer.Reset()
			}
		}
		attemptCtx, stopAttempt := context.WithTimeout(ctx, coordinatorControlTimeout)
		err := c.doWithHeaders(attemptCtx, http.MethodGet, path, nil, out, nil)
		stopAttempt()
		if ctx.Err() != nil {
			return errors.Join(ctx.Err(), err)
		}
		reason := coordinatorReadRetryReason(err)
		if err == nil || reason == "" || !poll && attempt == coordinatorReadAttempts {
			return err
		}
		delay := coordinatorReadBackoff(attempt, err)
		if poll {
			delay = coordinatorReadDelay(attempt, err)
		}
		if attempt == 1 {
			writer := c.readRetryWriter
			if writer == nil {
				writer = os.Stderr
			}
			if poll {
				fmt.Fprintf(writer, "coordinator polling read retry reason=%s\n", reason)
			} else {
				fmt.Fprintf(writer, "coordinator read retry %d/%d reason=%s\n", attempt, coordinatorReadAttempts-1, reason)
			}
		}
		if err := sleepContext(ctx, delay); err != nil {
			return err
		}
	}
}

func coordinatorReadRetryReason(err error) string {
	if err == nil || errors.Is(err, context.Canceled) {
		return ""
	}
	var decode coordinatorResponseDecodeError
	if errors.As(err, &decode) {
		return ""
	}
	var response CoordinatorHTTPError
	if errors.As(err, &response) {
		return coordinatorTransientUnavailableReason(err)
	}
	var network net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &network) && network.Timeout() {
		return "timeout"
	}
	if coordinatorReadConnectionInterrupted(err) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe) {
		return "connection_reset"
	}
	// net/http's idle-close sentinel is private and does not wrap io.EOF.
	for cause := err; cause != nil; cause = errors.Unwrap(cause) {
		if cause.Error() == "http: server closed idle connection" {
			return "connection_reset"
		}
	}
	return ""
}

func coordinatorTransientUnavailableReason(err error) string {
	if err == nil || errors.Is(err, context.Canceled) {
		return ""
	}
	var response CoordinatorHTTPError
	if errors.As(err, &response) {
		switch response.StatusCode {
		case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return fmt.Sprintf("http_%d", response.StatusCode)
		case http.StatusInternalServerError:
			switch strings.TrimSpace(response.Message) {
			case "error code: 1101":
				return "cloudflare_1101"
			case "error code: 1102":
				return "cloudflare_1102"
			}
		}
	}
	return ""
}

func coordinatorReadBackoff(attempt int, err error) time.Duration {
	return min(coordinatorReadDelay(attempt, err), coordinatorReadBackoffCap)
}

// Keep the server's minimum wait separate from the ordinary read policy's cap.
// Recovery must not probe an overloaded coordinator before its Retry-After.
func coordinatorReadDelay(attempt int, err error) time.Duration {
	delay := time.Second << min(attempt-1, 3)
	// Positive jitter avoids synchronized retries without shortening Retry-After.
	delay = min(delay+time.Duration(rand.Int64N(int64(delay/4))), coordinatorReadBackoffCap)
	return max(delay, coordinatorRetryAfter(err))
}

func coordinatorRetryAfter(err error) time.Duration {
	var response CoordinatorHTTPError
	if errors.As(err, &response) {
		return response.retryAfter
	}
	return 0
}

func coordinatorReadRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	// HTTP delay-seconds has no sign. Parse in the signed duration domain
	// and saturate before multiplying, even for an out-of-range header.
	if len(value) > 0 && value[0] >= '0' && value[0] <= '9' {
		if seconds, err := strconv.ParseInt(value, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
			return time.Duration(min(seconds, int64(math.MaxInt64/time.Second))) * time.Second
		}
	}
	if date, err := http.ParseTime(value); err == nil {
		return max(date.Sub(now), 0)
	}
	return 0
}
