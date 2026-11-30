package tool

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
)

// errConnReset 取标准库在连接被对端重置时的错误文本。
var errConnReset = errors.New("wsarecv: An existing connection was forcibly closed by the remote host")

// connReset 构造与真实网络中断形状一致的错误：标准库会把连接级错误包在
// *net.OpError 里，重试判断依赖这个类型信息，而不是错误文本。
func connReset() error {
	return &net.OpError{Op: "read", Net: "tcp", Err: errConnReset}
}

type flakyRangeReader struct {
	data []byte
	opens atomic.Int32
	// failOpen 前 failOpen 次打开直接失败。
	failOpen int32
	// failAfter 每次新开的流交付 failAfter 字节后中断，模拟传输中途断链。
	// 负数表示一个字节都不给就断。
	failAfter int
}

func (f *flakyRangeReader) RangeRead(ctx context.Context, r http_range.Range) (io.ReadCloser, error) {
	n := f.opens.Add(1)
	if f.failOpen > 0 && n <= f.failOpen {
		return nil, connReset()
	}
	start := r.Start
	if start < 0 {
		start = 0
	}
	end := int64(len(f.data))
	if r.Length >= 0 && start+r.Length < end {
		end = start + r.Length
	}
	body := f.data[start:end]
	if f.failAfter < 0 {
		return &failingReadCloser{Reader: bytes.NewReader(nil)}, nil
	}
	if f.failAfter > 0 && len(body) > f.failAfter {
		body = body[:f.failAfter]
		return &failingReadCloser{Reader: bytes.NewReader(body)}, nil
	}
	return io.NopCloser(bytes.NewReader(body)), nil
}

type failingReadCloser struct {
	*bytes.Reader
}

func (f *failingReadCloser) Read(p []byte) (int, error) {
	n, err := f.Reader.Read(p)
	if err == io.EOF {
		return n, connReset()
	}
	return n, err
}

func (f *failingReadCloser) Close() error { return nil }

// newTestReader 用固定重试参数构造，不依赖全局设置，且退避间隔为 0 以免拖慢测试。
func newTestReader(rr *flakyRangeReader, total int64, retries int) *resumableStreamReader {
	return newResumableReaderWithRetry(rr, context.Background(), total, retries, 0)
}

func TestResumableStreamReaderResumesFromDeliveredOffset(t *testing.T) {
	payload := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	src := &flakyRangeReader{data: payload, failAfter: 7}
	r := newTestReader(src, int64(len(payload)), 3)

	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("expected reader to recover from interruption, got error: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("data mismatch:\n got=%q\nwant=%q", got, payload)
	}
	if opens := src.opens.Load(); opens < 2 {
		t.Fatalf("expected at least one re-open after interruption, got %d", opens)
	}
}

func TestResumableStreamReaderRecoversFromOpenFailure(t *testing.T) {
	payload := []byte("abcdefghij")
	src := &flakyRangeReader{data: payload, failOpen: 2}
	r := newTestReader(src, int64(len(payload)), 3)

	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("expected reader to retry open failures, got error: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("data mismatch: got=%q want=%q", got, payload)
	}
}

func TestResumableStreamReaderGivesUpAfterRetries(t *testing.T) {
	payload := []byte("abcdefghij")
	// 每次打开都立刻断链、一个字节都拿不到，这样重试预算不会被重置，
	// 才能验证上限确实生效。
	src := &flakyRangeReader{data: payload, failAfter: -1}
	r := newTestReader(src, int64(len(payload)), 1)

	got, err := io.ReadAll(r)
	if err == nil {
		t.Fatal("expected an error once retries are exhausted")
	}
	if len(got) != 0 {
		t.Fatalf("expected no bytes delivered, got %q", got)
	}
	if opens := src.opens.Load(); opens != 2 {
		t.Fatalf("expected 1 initial open + 1 retry, got %d opens", opens)
	}
}

func TestResumableStreamReaderDoesNotOverRead(t *testing.T) {
	payload := []byte("hello world")
	src := &flakyRangeReader{data: append(append([]byte{}, payload...), []byte("LEFTOVER")...)}
	r := newTestReader(src, int64(len(payload)), 3)

	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("reader must stop at declared size: got=%q want=%q", got, payload)
	}
}

func TestResumableStreamReaderZeroRetryFailsFast(t *testing.T) {
	payload := []byte("abcdefghij")
	src := &flakyRangeReader{data: payload, failAfter: 3}
	r := newTestReader(src, int64(len(payload)), 0)

	if _, err := io.ReadAll(r); err == nil {
		t.Fatal("expected immediate failure when retries are disabled")
	}
	if opens := src.opens.Load(); opens != 1 {
		t.Fatalf("expected exactly one open with retries disabled, got %d", opens)
	}
}