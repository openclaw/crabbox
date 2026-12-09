package cli

import (
	"context"
	"net"
	"sync"
	"time"
)

type sshReadinessPortResult struct {
	err       error
	checkedAt time.Time
}

type sshReadinessPortProbes struct {
	ctx      context.Context
	host     string
	ports    []string
	dial     func(context.Context, string, string) (net.Conn, error)
	results  []<-chan sshReadinessPortResult
	stopPool func()
	stopped  bool
}

// Probe concurrently but consume results in configured order. A silent primary
// keeps its priority without also starting the fallback's timeout afterward.
func startSSHReadinessPortProbes(ctx context.Context, host string, ports []string, dial func(context.Context, string, string) (net.Conn, error)) *sshReadinessPortProbes {
	p := &sshReadinessPortProbes{ctx: ctx, host: host, ports: ports, dial: dial}
	ctx, cancel := context.WithCancel(ctx)
	p.results = make([]<-chan sshReadinessPortResult, len(ports))
	outputs := make([]chan sshReadinessPortResult, len(ports))
	jobs := make(chan int, len(ports))
	for i := range ports {
		outputs[i] = make(chan sshReadinessPortResult, 1)
		p.results[i] = outputs[i]
		jobs <- i
	}
	close(jobs)
	primaryDone := make(chan struct{})
	fallbacks := make(chan struct{})
	startFallbacks := sync.OnceFunc(func() { close(fallbacks) })
	// Healthy primary connections do not need speculative fallback traffic.
	timer := time.AfterFunc(250*time.Millisecond, func() {
		select {
		case <-primaryDone:
		default:
			startFallbacks()
		}
	})
	var workers sync.WaitGroup
	for range min(len(ports), 4) {
		workers.Go(func() {
			for i := range jobs {
				if i != 0 {
					select {
					case <-fallbacks:
					case <-ctx.Done():
						return
					}
				}
				if ctx.Err() != nil {
					return
				}
				conn, err := dial(ctx, "tcp", net.JoinHostPort(host, ports[i]))
				if conn != nil {
					_ = conn.Close()
				}
				if i == 0 {
					close(primaryDone)
					if err != nil {
						startFallbacks()
					}
				}
				outputs[i] <- sshReadinessPortResult{err: err, checkedAt: time.Now()}
			}
		})
	}
	p.stopPool = sync.OnceFunc(func() {
		timer.Stop()
		cancel()
		workers.Wait()
	})
	return p
}

func (p *sshReadinessPortProbes) stop() {
	p.stopPool()
	p.stopped = true
}

func (p *sshReadinessPortProbes) next(index int) error {
	if !p.stopped {
		select {
		case result := <-p.results[index]:
			// A fallback may start listening while an earlier dial times out.
			// Refresh aged observations once, rather than delaying another round.
			if time.Since(result.checkedAt) < 250*time.Millisecond {
				if result.err == nil {
					p.stop()
				}
				return result.err
			}
		case <-p.ctx.Done():
			p.stop()
			return p.ctx.Err()
		}
		p.stop()
	}
	// Join before any fresh dial or SSH operation, keeping the four-dial bound.
	// Fresh probes use the parent context, not the canceled speculative scope.
	conn, err := p.dial(p.ctx, "tcp", net.JoinHostPort(p.host, p.ports[index]))
	if conn != nil {
		_ = conn.Close()
	}
	return err
}
