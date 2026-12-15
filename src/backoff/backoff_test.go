package backoff

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestDelay(t *testing.T) {
	const limit = 5 * time.Minute

	tests := []struct {
		name string
		base time.Duration
		try  int
		want time.Duration
	}{
		{name: "first retry waits the base delay", base: 5 * time.Second, try: 1, want: 5 * time.Second},
		{name: "second retry doubles", base: 5 * time.Second, try: 2, want: 10 * time.Second},
		{name: "third retry doubles again", base: 5 * time.Second, try: 3, want: 20 * time.Second},
		{name: "growth stops at the limit", base: 5 * time.Second, try: 10, want: limit},
		{name: "huge try does not overflow", base: 5 * time.Second, try: 200, want: limit},
		{name: "base above the limit is kept", base: 10 * time.Minute, try: 3, want: 10 * time.Minute},
		{name: "zero base never waits", base: 0, try: 4, want: 0},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			got := Delay(testCase.base, testCase.try, limit)
			if got != testCase.want {
				t.Fatalf("Delay(%s, %d) = %s, want %s", testCase.base, testCase.try, got, testCase.want)
			}
		})
	}
}

func TestSleepReturnsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	started := time.Now()

	err := Sleep(ctx, time.Hour)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Sleep error = %v, want context.Canceled", err)
	}

	if time.Since(started) > time.Second {
		t.Fatalf("Sleep waited %s after cancellation", time.Since(started))
	}
}
