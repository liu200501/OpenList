package tool

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"syscall"
	"time"
)

const maxStreamRetryInterval = 10 * time.Second

func sleepStreamBackoff(ctx context.Context, intervalMs int, attempt int) error {
	if intervalMs <= 0 {
		return nil
	}
	d := time.Duration(intervalMs) * time.Millisecond << min(attempt, 5)
	if d > maxStreamRetryInterval {
		d = maxStreamRetryInterval
	}
	d = d*3/4 + time.Duration(rand.Int64N(int64(d)/2+1))
	if d > maxStreamRetryInterval {
		d = maxStreamRetryInterval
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

// isRetryableStreamErr 判断读流过程中的错误是否值得重连。
// 取消、4xx 一类确定性错误不重试，避免把已失效的链接重试到天荒地老。
func isRetryableStreamErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
		return false
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var sysErr syscall.Errno
	if errors.As(err, &sysErr) {
		switch sysErr {
		case syscall.ECONNRESET, syscall.ECONNREFUSED, syscall.ECONNABORTED,
			syscall.ETIMEDOUT, syscall.EPIPE, syscall.EHOSTUNREACH, syscall.ENETUNREACH:
			return true
		}
		return false
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}