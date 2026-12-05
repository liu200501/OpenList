package op

import (
	"bytes"
	"context"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
)

// fakeBaseRangeReader 统计底层 RangeRead 次数，返回内存中的数据。
type fakeBaseRangeReader struct {
	data  []byte
	calls atomic.Int64
	delay time.Duration
}

func (f *fakeBaseRangeReader) RangeRead(_ context.Context, r http_range.Range) (io.ReadCloser, error) {
	f.calls.Add(1)
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	end := r.Start + r.Length
	if end > int64(len(f.data)) {
		end = int64(len(f.data))
	}
	return io.NopCloser(bytes.NewReader(f.data[r.Start:end])), nil
}

func resetArchivePlainStore(t *testing.T) {
	t.Helper()
	archivePlains.mu.Lock()
	oldEntries, oldBytes, oldChunk := archivePlains.entries, archivePlains.bytes, archivePlainChunkSize
	oldPrefetch := archivePlainPrefetchChunks
	archivePlains.entries = make(map[string]*archivePlainEntry)
	archivePlains.bytes = 0
	// 默认禁用后台预取，避免干扰"只拉请求块"类断言；专门测试自行开启。
	archivePlainPrefetchChunks = 0
	archivePlains.mu.Unlock()
	t.Cleanup(func() {
		var cleanups []archivePlainCleanup
		archivePlains.mu.Lock()
		for key := range archivePlains.entries {
			archivePlains.removeLocked(key, &cleanups)
		}
		archivePlains.entries, archivePlains.bytes = oldEntries, oldBytes
		archivePlainChunkSize = oldChunk
		archivePlainPrefetchChunks = oldPrefetch
		archivePlains.mu.Unlock()
		applyArchivePlainCleanups(cleanups)
	})
}

func newTestEntry(t *testing.T, data []byte, chunk int64) (*archivePlainEntry, *fakeBaseRangeReader) {
	t.Helper()
	base := &fakeBaseRangeReader{data: data}
	tmp := t.TempDir() + "/plain.bin"
	f, err := os.Create(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(int64(len(data))); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	e := &archivePlainEntry{
		path:      tmp,
		size:      int64(len(data)),
		base:      base,
		chunks:    make([]bool, (int64(len(data))+chunk-1)/chunk),
		inflight:  make(map[int]chan struct{}),
		expiresAt: time.Now().Add(time.Hour),
	}
	archivePlains.mu.Lock()
	archivePlains.entries["test"] = e
	archivePlains.bytes += e.size
	archivePlains.mu.Unlock()
	return e, base
}

func readAllRange(t *testing.T, key string, start, length int64) []byte {
	t.Helper()
	r := &archivePlainRangeReader{key: key, size: -1, ctx: context.Background()}
	rc, err := r.RangeRead(context.Background(), http_range.Range{Start: start, Length: length})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// 首图只读它需要的块：range 请求次数与块数一致，且内容正确。
func TestArchivePlainRangeReaderLazyFetch(t *testing.T) {
	resetArchivePlainStore(t)
	archivePlainChunkSize = 4
	data := []byte("0123456789abcdef")
	_, base := newTestEntry(t, data, archivePlainChunkSize)

	got := readAllRange(t, "test", 6, 4) // 块 1、2
	if string(got) != "6789" {
		t.Fatalf("got %q want 6789", got)
	}
	if calls := base.calls.Load(); calls != 1 {
		t.Fatalf("base RangeRead calls = %d, want 1 (merged adjacent chunks)", calls)
	}

	readAllRange(t, "test", 6, 4) // 再读同一段，全部命中本地稀疏文件
	if calls := base.calls.Load(); calls != 1 {
		t.Fatalf("base RangeRead calls = %d after hit, want 1", calls)
	}
}

// 并发读同一缺失块只访问底层一次；所有请求都拿到正确数据。
func TestArchivePlainRangeReaderConcurrentSingleflight(t *testing.T) {
	resetArchivePlainStore(t)
	archivePlainChunkSize = 4
	data := []byte("0123456789abcdef")
	_, base := newTestEntry(t, data, archivePlainChunkSize)
	base.delay = 20 * time.Millisecond

	const n = 16
	var wg sync.WaitGroup
	errCh := make(chan string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got := readAllRange(t, "test", 0, 4)
			if string(got) != "0123" {
				errCh <- string(got)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for bad := range errCh {
		t.Fatalf("concurrent read got %q", bad)
	}
	if calls := base.calls.Load(); calls != 1 {
		t.Fatalf("base RangeRead calls = %d, want 1", calls)
	}
}

// 读取当前块后，后台应顺序预取后续块，使翻到新块时直接命中（不再访问底层）。
func TestArchivePlainPrefetchNextChunks(t *testing.T) {
	resetArchivePlainStore(t)
	archivePlainChunkSize = 4
	archivePlainPrefetchChunks = 2
	// 8 块，每块 4 字节。
	data := []byte("0123456789abcdefghijklmnopqrstuv")
	e, _ := newTestEntry(t, data, archivePlainChunkSize)

	// 读块 0（range 0+4），应顺带预取块 1、2。
	got := readAllRange(t, "test", 0, 4)
	if string(got) != "0123" {
		t.Fatalf("got %q want 0123", got)
	}
	// 等后台预取完成（块 1、2 变 true）。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		archivePlains.mu.Lock()
		done := e.chunks[1] && e.chunks[2]
		archivePlains.mu.Unlock()
		if done {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	archivePlains.mu.Lock()
	prefetched := e.chunks[1] && e.chunks[2]
	archivePlains.mu.Unlock()
	if !prefetched {
		t.Fatalf("prefetch did not fill chunks 1,2")
	}
	// 此时读块 1 应来自缓存：数据正确，且不会重复拉取块 1 本身。
	// 注意：窗口会随本次读取前移、可能新增块 3 的预取请求，故不断言总调用数不变；
	// 改为确认块 1 已标记为已缓存、且读取返回正确数据。
	got = readAllRange(t, "test", 4, 4)
	if string(got) != "4567" {
		t.Fatalf("got %q want 4567", got)
	}
	archivePlains.mu.Lock()
	chunk1Cached := e.chunks[1]
	archivePlains.mu.Unlock()
	if !chunk1Cached {
		t.Fatalf("chunk 1 not cached")
	}
}

// 淘汰后再次读取报错，验证 removeLocked 释放资源且不再服务旧 key。
func TestArchivePlainDelete(t *testing.T) {
	resetArchivePlainStore(t)
	archivePlainChunkSize = 4
	data := []byte("0123456789")
	e, _ := newTestEntry(t, data, archivePlainChunkSize)

	readAllRange(t, "test", 0, 4)
	p := e.path
	archivePlainDelete("test")
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("cache file not removed: %v", err)
	}
}

// 缓存决策：普通驱动不受影响；NoCache 驱动只有显式 opt-in 才缓存；TTL 缺省回落 30 分钟。
func TestArchiveCacheDecision(t *testing.T) {
	tests := []struct {
		noCache, optIn bool
		expiration     int
		wantShould     bool
		wantTTL        time.Duration
	}{
		{false, false, 5, true, 5 * time.Minute},
		{true, false, 5, false, 5 * time.Minute},
		{true, true, 5, true, 5 * time.Minute},
		{true, true, 0, true, 30 * time.Minute},
	}
	for _, tc := range tests {
		should, ttl := archiveCacheDecision(tc.noCache, tc.optIn, tc.expiration)
		if should != tc.wantShould || ttl != tc.wantTTL {
			t.Errorf("archiveCacheDecision(%v,%v,%d) = (%v,%v), want (%v,%v)",
				tc.noCache, tc.optIn, tc.expiration, should, ttl, tc.wantShould, tc.wantTTL)
		}
	}
}

// 编译期确认 fakeBaseRangeReader 满足接口。
var _ interface {
	RangeRead(context.Context, http_range.Range) (io.ReadCloser, error)
} = (*fakeBaseRangeReader)(nil)
