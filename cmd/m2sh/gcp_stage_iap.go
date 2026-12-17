package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Native IAP listeners handled the deploy POST that timed out over the
// per-connection stdin relay. Only trust readiness from our own subprocesses.
func (g stageGCP) tunnels(ctx context.Context, instance, zone string) (context.Context, func(), error) {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	stop := func() {
		cancel()
		wg.Wait()
	}
	for _, port := range []int{3210, 3211} {
		cmd := g.command(ctx, "compute", "start-iap-tunnel", instance, fmt.Sprint(port), "--zone="+zone,
			fmt.Sprintf("--local-host-port=127.0.0.1:%d", port), "--iap-tunnel-disable-connection-check")
		cmd.Env = append(cmd.Env, "PYTHONUNBUFFERED=1")
		out, err := cmd.StdoutPipe()
		if err != nil {
			stop()
			return nil, nil, err
		}
		if err := cmd.Start(); err != nil {
			stop()
			return nil, nil, fmt.Errorf("start gcloud IAP: %w", err)
		}
		ready := make(chan struct{}, 1)
		wg.Go(func() {
			scanner := bufio.NewScanner(out)
			announcement := fmt.Sprintf("Listening on port [%d].", port)
			for scanner.Scan() {
				if announcement != "" && scanner.Text() == announcement {
					ready <- struct{}{}
					announcement = ""
				}
			}
			// Losing either listener must also cancel any pending admin request.
			cancel()
			_ = cmd.Wait() // canceled listeners normally exit by signal
		})
		select {
		case <-ready:
		case <-ctx.Done():
			stop()
			return nil, nil, errors.New("IAP exited; check Google access and free loopback ports 3210 and 3211")
		case <-time.After(30 * time.Second):
			stop()
			return nil, nil, fmt.Errorf("IAP did not confirm ownership of port %d", port)
		}
	}
	return ctx, stop, nil
}

// The startup script publishes the first version after the VM boots.
func (g stageGCP) adminKey(ctx context.Context, secret string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	for {
		key, err := g.run(ctx, "secrets", "versions", "access", "latest", "--secret="+secret)
		if err == nil && key != "" {
			return key, nil
		}
		select {
		case <-ctx.Done():
			return "", errors.Join(errors.New("check GCP VM startup and Secret Manager access"), ctx.Err(), err)
		case <-time.After(5 * time.Second):
		}
	}
}
