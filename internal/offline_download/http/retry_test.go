package http

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

func connReset() error {
	return &net.OpError{Op: "read", Net: "tcp", Err: errors.New("wsarecv: connection forcibly closed")}
}

func TestIsRetryableNetErrRetriesConnectionFailures(t *testing.T) {
	cases := map[string]error{
		"op error":        connReset(),
		"eof":             io.EOF,
		"unexpected":      io.ErrUnexpectedEOF,
		"dial refused":    &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connectex: connection refused")},
		"dial timed out":  &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("i/o timeout")},
	}
	for name, err := range cases {
		if !isRetryableNetErr(err) {
			t.Fatalf("%s should be retryable", name)
		}
	}
}

func TestIsRetryableNetErrStopsOnDeterministicFailures(t *testing.T) {
	cases := map[string]error{
		"nil":      nil,
		"canceled": context.Canceled,
		"deadline": context.DeadlineExceeded,
		"dns":      &net.DNSError{Err: "no such host", IsNotFound: true},
		"plain":    errors.New("something deterministic"),
	}
	for name, err := range cases {
		if isRetryableNetErr(err) {
			t.Fatalf("%s should not be retryable", name)
		}
	}
}

func TestIsRetryableStatus(t *testing.T) {
	retryable := []int{408, 425, 429, 500, 502, 503, 504, 599}
	for _, code := range retryable {
		if !isRetryableStatus(code) {
			t.Fatalf("status %d should be retryable", code)
		}
	}
	// 4xx 不重试：签名过期这类失败重发也没结果，只会拖长任务。
	notRetryable := []int{400, 401, 403, 404, 416}
	for _, code := range notRetryable {
		if isRetryableStatus(code) {
			t.Fatalf("status %d should not be retryable", code)
		}
	}
}

func TestBackoffGrowsAndStaysBounded(t *testing.T) {
	base := 100 * time.Millisecond
	prev := time.Duration(0)
	for attempt := 0; attempt < 8; attempt++ {
		d := backoff(base, attempt)
		if d <= 0 {
			t.Fatalf("backoff must be positive for attempt %d, got %v", attempt, d)
		}
		if d > maxRetryInterval {
			t.Fatalf("backoff %v exceeds cap %v", d, maxRetryInterval)
		}
		// 抖动允许小幅回落，但不该出现数量级倒退。
		if attempt > 0 && d < prev/4 {
			t.Fatalf("backoff shrank unexpectedly: %v -> %v", prev, d)
		}
		prev = d
	}
}

func TestBackoffZeroBaseIsNoWait(t *testing.T) {
	if got := backoff(0, 3); got != 0 {
		t.Fatalf("zero base must produce zero wait, got %v", got)
	}
}

func TestSleepBackoffHonoursContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sleepBackoff(ctx, time.Hour, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}