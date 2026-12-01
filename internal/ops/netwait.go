package ops

import (
	"context"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/neoautomata/restic-ops/internal/restic"
)

const (
	networkProbeAttemptTimeout  = 5 * time.Second
	telemetryGraceAfterRepoWait = 15 * time.Second
	maxBestEffortTelemetryWait  = 15 * time.Second
)

type networkWaitedKey struct{}

// NetworkProbeFunc checks whether a remote TCP address (host:port) accepts connections.
type NetworkProbeFunc func(ctx context.Context, addr string) error

type networkWaitResult struct {
	InfoMessages []string
	WarnMessages []string
}

func defaultNetworkProbe(ctx context.Context, addr string) error {
	d := net.Dialer{Timeout: networkProbeAttemptTimeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	// Ignore close errors because the TCP handshake probe already succeeded and exchanges no data on the socket.
	_ = conn.Close()
	return nil
}

func networkWaitDelay(attempt int, remaining time.Duration) time.Duration {
	if remaining <= 0 {
		return 0
	}
	var d time.Duration
	switch attempt {
	case 0:
		d = 1 * time.Second
	case 1:
		d = 2 * time.Second
	default:
		// Align the 5s steady interval with Go's pure-Go /etc/resolv.conf reload cadence.
		d = 5 * time.Second
	}
	if remaining < d {
		return remaining
	}
	return d
}

func (s *Service) sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	if s.sleep != nil {
		return s.sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (s *Service) collectTelemetryAddresses(exclude string) []string {
	var addrs []string
	seen := make(map[string]bool)
	if exclude != "" {
		seen[exclude] = true
	}
	addEndpoint := func(enabled bool, endpoint string) {
		if !enabled || endpoint == "" {
			return
		}
		addr, ok := restic.ExtractRemoteAddress("rest:" + endpoint)
		if !ok || seen[addr] {
			return
		}
		seen[addr] = true
		addrs = append(addrs, addr)
	}
	addEndpoint(s.cfg.Telemetry.Metrics.Enabled, s.cfg.Telemetry.Metrics.Endpoint)
	addEndpoint(s.cfg.Telemetry.Logs.Enabled, s.cfg.Telemetry.Logs.Endpoint)
	return addrs
}

func (s *Service) waitForAddress(
	ctx context.Context,
	kind string,
	addr string,
	deadline time.Time,
	reportTimeout time.Duration,
	progressOut io.Writer,
) (waited time.Duration, attempts int, err error) {
	start := s.now()
	var slept time.Duration
	effectiveNow := func() time.Time {
		now := s.now()
		if minNow := start.Add(slept); now.Before(minNow) {
			return minNow
		}
		return now
	}

	var lastErr error
	for attempt := 0; ; attempt++ {
		if cErr := ctx.Err(); cErr != nil {
			return effectiveNow().Sub(start), attempt, cErr
		}
		remaining := deadline.Sub(effectiveNow())
		if remaining <= 0 {
			if lastErr == nil {
				lastErr = context.DeadlineExceeded
			}
			return effectiveNow().Sub(start), attempt, lastErr
		}

		attemptTimeout := networkProbeAttemptTimeout
		if remaining < attemptTimeout {
			attemptTimeout = remaining
		}
		attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
		probeErr := s.networkProbe(attemptCtx, addr)
		cancel()

		if probeErr == nil {
			return effectiveNow().Sub(start), attempt, nil
		}
		if cErr := ctx.Err(); cErr != nil {
			return effectiveNow().Sub(start), attempt, cErr
		}
		lastErr = probeErr

		remaining = deadline.Sub(effectiveNow())
		if remaining <= 0 {
			return effectiveNow().Sub(start), attempt + 1, lastErr
		}

		if attempt == 0 && reportTimeout > 0 {
			writeLogLine(progressOut, "[restic-ops] %s endpoint %s is not reachable yet. Wait up to %s for network.\n", kind, addr, reportTimeout)
		}

		delay := networkWaitDelay(attempt, remaining)
		if delay <= 0 {
			return effectiveNow().Sub(start), attempt + 1, lastErr
		}
		if sErr := s.sleepCtx(ctx, delay); sErr != nil {
			return effectiveNow().Sub(start), attempt + 1, sErr
		}
		slept += delay
	}
}

func (s *Service) waitForNetwork(ctx context.Context, needRepo bool, progressOut io.Writer) (networkWaitResult, error) {
	var res networkWaitResult
	if err := ctx.Err(); err != nil {
		return res, err
	}
	if waited, ok := ctx.Value(networkWaitedKey{}).(bool); ok && waited {
		return res, nil
	}
	timeout := s.cfg.Runtime.NetworkWaitTimeout.Duration
	if timeout <= 0 {
		return res, nil
	}

	var repoAddr string
	if needRepo && s.restic != nil {
		addr, remote, err := s.restic.RemoteAddress()
		if err != nil {
			return res, err
		}
		if remote {
			repoAddr = addr
		}
	}

	telemetryAddrs := s.collectTelemetryAddresses(repoAddr)
	if repoAddr == "" && len(telemetryAddrs) == 0 {
		return res, nil
	}

	start := s.now()
	deadline := start.Add(timeout)

	if repoAddr != "" {
		waited, attempts, err := s.waitForAddress(ctx, "repository", repoAddr, deadline, timeout, progressOut)
		if err != nil {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			return res, fmt.Errorf("wait for repository endpoint %s timed out after %s: %w", repoAddr, timeout, err)
		}
		if attempts > 0 {
			res.InfoMessages = append(res.InfoMessages,
				fmt.Sprintf("[restic-ops] repository endpoint %s is reachable after %s.", repoAddr, formatWaitDuration(waited)))

			// After waiting for Wi-Fi or DNS to reach the repository, allow a brief non-fatal grace check for telemetry endpoints.
			for _, tAddr := range telemetryAddrs {
				remaining := deadline.Sub(s.now())
				if remaining <= 0 {
					break
				}
				grace := telemetryGraceAfterRepoWait
				if remaining < grace {
					grace = remaining
				}
				tDeadline := s.now().Add(grace)
				tWaited, tAttempts, tErr := s.waitForAddress(ctx, "telemetry", tAddr, tDeadline, 0, nil)
				if tErr != nil {
					if ctx.Err() != nil {
						return res, ctx.Err()
					}
					res.WarnMessages = append(res.WarnMessages,
						fmt.Sprintf("WARNING: telemetry endpoint %s is not reachable yet: %v", tAddr, tErr))
					continue
				}
				if tAttempts > 0 {
					res.InfoMessages = append(res.InfoMessages,
						fmt.Sprintf("[restic-ops] telemetry endpoint %s is reachable after %s.", tAddr, formatWaitDuration(tWaited)))
				}
			}
		}
		return res, nil
	}

	// Local or non-TCP repository with enabled telemetry: wait best-effort for telemetry endpoints.
	telemetryTimeout := min(maxBestEffortTelemetryWait, timeout)
	telemetryDeadline := start.Add(telemetryTimeout)
	for _, tAddr := range telemetryAddrs {
		if !s.now().Before(telemetryDeadline) {
			break
		}
		tWaited, tAttempts, tErr := s.waitForAddress(ctx, "telemetry", tAddr, telemetryDeadline, telemetryTimeout, progressOut)
		if tErr != nil {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			res.WarnMessages = append(res.WarnMessages,
				fmt.Sprintf("WARNING: telemetry endpoint %s remained unreachable after %s: %v", tAddr, telemetryTimeout, tErr))
			continue
		}
		if tAttempts > 0 {
			res.InfoMessages = append(res.InfoMessages,
				fmt.Sprintf("[restic-ops] telemetry endpoint %s is reachable after %s.", tAddr, formatWaitDuration(tWaited)))
		}
	}
	return res, nil
}

func formatWaitDuration(d time.Duration) time.Duration {
	if d < time.Second {
		return d.Round(time.Millisecond)
	}
	return d.Round(time.Second)
}
