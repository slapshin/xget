// Package backoff computes and waits out exponentially growing delays between
// repeated tries of an operation.
package backoff

import (
	"context"
	"fmt"
	"time"
)

// Delay returns how long to wait after the given failed try (1-based): the
// base delay, doubled for every try after the first and capped at limit. A
// base already above the limit is used as is, and a zero base means no wait.
func Delay(base time.Duration, try int, limit time.Duration) time.Duration {
	delay := base

	for range try - 1 {
		if delay >= limit {
			break
		}

		delay *= 2
	}

	// The last doubling can overshoot the limit; clamp it back, unless the
	// base itself was already above the limit.
	return min(delay, max(base, limit))
}

// Sleep waits for the delay, returning early with the context's error when it
// is cancelled.
func Sleep(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return fmt.Errorf("waiting to retry: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}
