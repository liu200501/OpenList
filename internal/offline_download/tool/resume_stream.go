package tool

import (
	"context"
	"fmt"
	"io"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/setting"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	log "github.com/sirupsen/logrus"
)

const (
	defaultStreamMaxRetry      = 3
	defaultStreamRetryInterval = 500
)

func streamRetryConfig() (int, int) {
	retries := setting.GetInt(conf.SimpleHttpMaxRetry, defaultStreamMaxRetry)
	if retries < 0 {
		retries = 0
	}
	interval := setting.GetInt(conf.SimpleHttpRetryInterval, defaultStreamRetryInterval)
	if interval < 0 {
		interval = 0
	}
	return retries, interval
}

// resumableStreamReader 把一次顺序读取包装成可在断线后续传的读取器。
//
// 它只记录自己的绝对偏移量：每次重新拉取的范围起点都是「已交付字节数」，
// 因此已经交给上传侧的字节不会被重复交付，上传侧看不到中间断过。
//
// 只支持前进，不支持回退。若上传侧要求重读已交付的偏移，说明它在做分片校验
// 重传，超出本读取器的能力边界；此时直接报错，而不是静默返回错位数据。
type resumableStreamReader struct {
	ctx       context.Context
	total     int64
	delivered int64
	rr        model.RangeReaderIF
	cur       io.ReadCloser
	retries   int
	interval  int
	// attempts 是未获得任何新数据前的连续失败次数。
	// 它必须跨 Read 调用累积：断线往往发生在 Read 边界上，
	// 若每次 Read 都从 0 数起，重试上限就永远不会被触发。
	attempts int
}

func newResumableReader(rr model.RangeReaderIF, ctx context.Context, total int64) *resumableStreamReader {
	retries, interval := streamRetryConfig()
	return newResumableReaderWithRetry(rr, ctx, total, retries, interval)
}

func newResumableReaderWithRetry(rr model.RangeReaderIF, ctx context.Context, total int64, retries, intervalMs int) *resumableStreamReader {
	if total < 0 {
		total = 0
	}
	return &resumableStreamReader{
		ctx:      ctx,
		total:    total,
		rr:       rr,
		retries:  retries,
		interval: intervalMs,
	}
}

func (r *resumableStreamReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.delivered >= r.total {
		return 0, io.EOF
	}
	if int64(len(p)) > r.total-r.delivered {
		p = p[:r.total-r.delivered]
	}
	for {
		if r.cur == nil {
			rc, err := r.open(r.delivered)
			if err != nil {
				if r.attempts >= r.retries || !isRetryableStreamErr(err) {
					return 0, fmt.Errorf("failed to resume stream at offset %d: %w", r.delivered, err)
				}
				log.Warnf("offline stream: open at offset %d failed (attempt %d/%d): %v", r.delivered, r.attempts+1, r.retries, err)
				if err := sleepStreamBackoff(r.ctx, r.interval, r.attempts); err != nil {
					return 0, err
				}
				r.attempts++
				continue
			}
			r.cur = rc
			continue
		}
		n, err := r.cur.Read(p)
		r.delivered += int64(n)
		if n > 0 {
			// 拿到了新数据就说明连接是通的，重试预算重新计算。
			r.attempts = 0
			return n, err
		}
		if err == nil {
			return 0, nil
		}
		_ = r.cur.Close()
		r.cur = nil
		if r.attempts >= r.retries || !isRetryableStreamErr(err) {
			return 0, fmt.Errorf("stream interrupted at offset %d/%d: %w", r.delivered, r.total, err)
		}
		log.Warnf("offline stream: interrupted at offset %d/%d (attempt %d/%d): %v", r.delivered, r.total, r.attempts+1, r.retries, err)
		if err := sleepStreamBackoff(r.ctx, r.interval, r.attempts); err != nil {
			return 0, err
		}
		r.attempts++
	}
}

func (r *resumableStreamReader) open(offset int64) (io.ReadCloser, error) {
	return r.rr.RangeRead(r.ctx, http_range.Range{Start: offset, Length: r.total - offset})
}

func (r *resumableStreamReader) Close() error {
	if r.cur != nil {
		err := r.cur.Close()
		r.cur = nil
		return err
	}
	return nil
}