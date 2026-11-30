package http

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"syscall"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/setting"
)

const (
	defaultMaxRetry      = 3
	defaultRetryInterval = 500
	maxRetryInterval     = 10 * time.Second
)

func maxRetry() int {
	n := setting.GetInt(conf.SimpleHttpMaxRetry, defaultMaxRetry)
	if n < 0 {
		return 0
	}
	return n
}

func retryInterval() time.Duration {
	ms := setting.GetInt(conf.SimpleHttpRetryInterval, defaultRetryInterval)
	if ms < 0 {
		ms = 0
	}
	return time.Duration(ms) * time.Millisecond
}

// backoff 指数退避并加抖动，避免多个任务在同一时刻重试同一个节点。
func backoff(base time.Duration, attempt int) time.Duration {
	if base <= 0 {
		return 0
	}
	d := base << min(attempt, 5)
	if d > maxRetryInterval {
		d = maxRetryInterval
	}
	jitter := time.Duration(rand.Int64N(int64(d)/2 + 1))
	d = d*3/4 + jitter
	if d > maxRetryInterval {
		d = maxRetryInterval
	}
	return d
}

func sleepBackoff(ctx context.Context, base time.Duration, attempt int) error {
	d := backoff(base, attempt)
	if d <= 0 {
		return nil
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

// isRetryableNetErr 判断错误是否值得重发。
// 认证阶段的失败（握手 / 连接被重置）重试没有代价；取消和 DNS 不存在不重试，
// 因为它们不会自愈。
func isRetryableNetErr(err error) bool {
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
	var recordErr tls.RecordHeaderError
	if errors.As(err, &recordErr) {
		return true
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
	// 对端直接关连接时 stdlib 会返回 io.EOF 这类无类型信息的错误。
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	return false
}

// isRetryableStatus 只重试服务端临时性错误与限流，4xx 一律不重试，
// 否则会把「签名已过期」这类确定性失败掩盖成随机失败。
func isRetryableStatus(code int) bool {
	switch code {
	case 408, 425, 429:
		return true
	}
	return code >= 500 && code <= 599
}