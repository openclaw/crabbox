package cli

import (
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestCheckpointPortProbesOverlapAndPreserveOrder(t *testing.T) {
	started := make(chan string, 2)
	release := make(chan struct{})
	peer := make(chan net.Conn, 4)
	primaryError := errors.New("primary pending")
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		started <- address
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if address == "127.0.0.1:2222" {
			return nil, primaryError
		}
		local, remote := net.Pipe()
		if err := remote.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			_ = local.Close()
			_ = remote.Close()
			return nil, err
		}
		t.Cleanup(func() { _ = remote.Close() })
		peer <- remote
		return local, nil
	}
	probes := startSSHReadinessPortProbes(t.Context(), "127.0.0.1", []string{"2222", "22"}, dial)
	defer probes.stop()
	for range 2 {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("fallback dial waited for the primary timeout")
		}
	}
	close(release)
	if err := probes.next(0); err != primaryError {
		t.Fatalf("primary result: %v", err)
	}
	if err := probes.next(1); err != nil {
		t.Fatalf("fallback result: %v", err)
	}
	remote := <-peer
	if _, err := remote.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("probe connection was not closed: %v", err)
	}
}

func TestCheckpointPortProbesBoundAndJoinCancellation(t *testing.T) {
	var active, maximum atomic.Int32
	started := make(chan struct{}, 8)
	ports := make([]string, 12)
	for i := range ports {
		ports[i] = strconv.Itoa(2200 + i)
	}
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		n := active.Add(1)
		defer active.Add(-1)
		for old := maximum.Load(); n > old && !maximum.CompareAndSwap(old, n); old = maximum.Load() {
		}
		started <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	probes := startSSHReadinessPortProbes(t.Context(), "127.0.0.1", ports, dial)
	defer probes.stop()
	for range 4 {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent dials did not start")
		}
	}
	probes.stop()
	probes.stop()
	if active.Load() != 0 || maximum.Load() != 4 {
		t.Fatalf("active=%d maximum=%d", active.Load(), maximum.Load())
	}
}

func TestCheckpointPortProbesRefreshAgedFallback(t *testing.T) {
	for _, refused := range []bool{true, false} {
		t.Run(strconv.FormatBool(refused), func(t *testing.T) {
			primaryDone := make(chan struct{})
			var fallbackCalls atomic.Int32
			pending := errors.New("primary pending")
			dial := func(ctx context.Context, _, address string) (net.Conn, error) {
				if address == "127.0.0.1:2222" {
					select {
					case <-primaryDone:
						return nil, pending
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				if fallbackCalls.Add(1) == 1 {
					if refused {
						return nil, errors.New("fallback not listening yet")
					}
				}
				local, remote := net.Pipe()
				t.Cleanup(func() { _ = remote.Close() })
				return local, nil
			}
			probes := startSSHReadinessPortProbes(t.Context(), "127.0.0.1", []string{"2222", "22"}, dial)
			defer probes.stop()
			var observed sshReadinessPortResult
			select {
			case observed = <-probes.results[1]:
			case <-time.After(5 * time.Second):
				t.Fatal("fallback did not probe concurrently")
			}
			observed.checkedAt = time.Now().Add(-time.Second)
			aged := make(chan sshReadinessPortResult, 1)
			aged <- observed
			probes.results[1] = aged
			close(primaryDone)
			if err := probes.next(0); err != pending {
				t.Fatal(err)
			}
			if err := probes.next(1); err != nil {
				t.Fatal(err)
			}
			if fallbackCalls.Load() != 2 {
				t.Fatal("aged fallback was not observed again")
			}
		})
	}
}

func TestCheckpointPortProbesHealthyPrimaryAvoidsFallback(t *testing.T) {
	var fallbackCalls atomic.Int32
	dial := func(ctx context.Context, _, address string) (net.Conn, error) {
		if address != "127.0.0.1:2222" {
			fallbackCalls.Add(1)
		}
		local, remote := net.Pipe()
		t.Cleanup(func() { _ = remote.Close() })
		return local, nil
	}
	probes := startSSHReadinessPortProbes(t.Context(), "127.0.0.1", []string{"2222", "22"}, dial)
	defer probes.stop()
	if err := probes.next(0); err != nil {
		t.Fatal(err)
	}
	if fallbackCalls.Load() != 0 {
		t.Fatal("healthy primary opened an unnecessary fallback connection")
	}
}
