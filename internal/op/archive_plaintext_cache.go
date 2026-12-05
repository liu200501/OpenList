package op

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	log "github.com/sirupsen/logrus"
)

// 归档明文块缓存：解决 crypt + 远端盘上「同一压缩包里翻页查看多张图片」时，
// 每张图都要重新下载密文、重新解密、重新读中央目录的问题。
//
// 与单图解压缓存（extract_cache.go）分工：
//   - 本缓存保存压缩包本身的明文字节，按固定块惰性拉取，首图只付它真正读到的块；
//   - 单图缓存保存解压出来的单张图片。
//
// 首图只拉中央目录 + 图片所在块，不会因缓存变慢；翻页时中央目录与重叠块直接命中
// 本地稀疏文件，预加载的多张图通过 per-chunk singleflight 合并，只有一个请求访问远端。
const (
	archivePlainTTL        = 30 * time.Minute
	archivePlainSweepEvery = time.Minute
	archivePlainPrefix     = "openlist-archive-"
)

var (
	// 块大小与容量上限用变量，方便单测用小数值覆盖。
	archivePlainChunkSize int64 = 1 << 20                // 1 MiB
	archivePlainMaxBytes  int64 = 2 * 1024 * 1024 * 1024 // 2 GiB
	// archivePlainFetchConcurrency 是首次拉取明文块的并发度。
	// 实测 139 直链对并发敏感：8 并发配合 4MiB 分段最优（首图整包约 3s）；
	// 提到 16 并发/2MiB 反而因远端限流退化，故保持 8。
	archivePlainFetchConcurrency = 8
	// archivePlainMaxSegmentSize 限制单次远端 Range 的长度。
	// 连续块合并后的巨段（首图常需整包 40MB）若不分片，就只有一个 goroutine
	// 在拉，实测串行拉整包要 150s；切到 4MiB 后配合 8 并发降到数秒。
	archivePlainMaxSegmentSize int64 = 4 << 20 // 4 MiB
	// 单个压缩包超过该大小不建明文块缓存（稀疏文件占用大、收益下降），
	// 退回原有「单图解压缓存」链路。
	archivePlainMaxFileSize int64 = 512 * 1024 * 1024 // 512 MiB
	// archivePlainPrefetchChunks 是读取一个 range 后，后台顺序预取的后续明文块数。
	// 查看当前块时提前拉好下一块，翻到新块时直接命中本地缓存，不必临到跟前
	// 才等远端 139 拉取。1MiB 块约装 2 张图，16 块≈16MiB≈前 32 张，能覆盖一段
	// 连续翻页；再大则后台拉取与前台请求争抢 139 带宽、且稀疏文件占用上升。
	// 用变量便于单测禁用（设为 0）。
	archivePlainPrefetchChunks = 16
)

type archivePlainEntry struct {
	path      string
	size      int64
	base      model.RangeReaderIF // 底层（已解密）range reader
	link      *model.Link         // 底层 link，淘汰时释放其引用
	chunks    []bool              // 受 archivePlains.mu 保护
	inflight  map[int]chan struct{}
	readers   int
	createdAt time.Time
	expiresAt time.Time
}

type archivePlainStore struct {
	mu      sync.Mutex
	entries map[string]*archivePlainEntry
	bytes   int64
	started bool
}

var archivePlains = archivePlainStore{entries: make(map[string]*archivePlainEntry)}

// archivePlainKey 用挂载路径 + 归档路径 + 大小 + mtime 做身份，压缩包被替换会自动失效。
func archivePlainKey(storage driver.Driver, path string, obj model.Obj) string {
	identity := storage.GetStorage().MountPath + "|" + utils.FixAndCleanPath(path) + "|" +
		strconv.FormatInt(obj.GetSize(), 10) + "|" + strconv.FormatInt(obj.ModTime().UnixNano(), 10)
	sum := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(sum[:])
}

// archiveCacheDecision 判断归档 meta/list 是否独立缓存（不受 driver 的 NoCache 影响）。
// crypt 为保证普通目录直连源站而设置 NoCache=true，但解析一次 crypt 压缩包很贵，
// 因此 crypt 通过 CacheArchiveMetaList() 单独放行归档缓存。
func archiveCacheDecision(noCache, optIn bool, expirationMin int) (bool, time.Duration) {
	should := !noCache || optIn
	ttl := time.Minute * time.Duration(expirationMin)
	if should && optIn && ttl <= 0 {
		ttl = 30 * time.Minute
	}
	return should, ttl
}

func shouldCacheArchive(storage driver.Driver) bool {
	optIn := false
	if r, ok := storage.(interface{ CacheArchiveMetaList() bool }); ok {
		optIn = r.CacheArchiveMetaList()
	}
	should, _ := archiveCacheDecision(storage.Config().NoCache, optIn,
		storage.GetStorage().CacheExpiration)
	return should
}

func archiveCacheTTL(storage driver.Driver) time.Duration {
	optIn := false
	if r, ok := storage.(interface{ CacheArchiveMetaList() bool }); ok {
		optIn = r.CacheArchiveMetaList()
	}
	_, ttl := archiveCacheDecision(storage.Config().NoCache, optIn,
		storage.GetStorage().CacheExpiration)
	return ttl
}

// wrapArchiveLink 把底层 Link 包一层明文块缓存，再交给 archive 工具。
// 底层 Link 的所有权转交给缓存条目（条目淘汰时 Close），每个请求返回的新 Link
// 不持有任何资源，因此请求结束关闭它不会影响其它请求共享的明文文件。
//
// 有过期时间的 Link 不走本缓存：过期后底层资源可能已被回收，无法长期持有。
func wrapArchiveLink(ctx context.Context, storage driver.Driver, path string,
	obj model.Obj, l *model.Link) (*model.Link, error) {
	// 只缓存驱动自带 RangeReader 的链路（crypt、139 等增强驱动）。
	// 纯 URL 直链走 HTTP 缓存即可，套本地稀疏文件反而占用磁盘、无额外收益。
	if l == nil || l.Expiration != nil || l.RangeReader == nil {
		return l, nil
	}
	size := l.ContentLength
	if size <= 0 {
		size = obj.GetSize()
	}
	if size <= 0 || size > archivePlainMaxFileSize {
		return l, nil // 大小未知/超大包，退回原链路（单图缓存仍生效）
	}
	key := archivePlainKey(storage, path, obj)

	archivePlains.mu.Lock()
	_, exists := archivePlains.entries[key]
	archivePlains.mu.Unlock()
	if exists {
		// 已有缓存，不需要底层 reader；但本次从 op.Link 拿到的一次引用仍须归还。
		_ = l.Close()
	} else {
		base, err := stream.GetRangeReaderFromLink(size, l)
		if err != nil {
			_ = l.Close()
			return nil, err
		}
		archivePlains.startSweeper()
		// create 成功时接管 l 的引用（条目淘汰时 Close）；失败时由 create 归还。
		if err := archivePlains.create(key, size, base, l); err != nil {
			return nil, err
		}
	}
	// 返回的新 Link 不持有共享缓存资源，请求结束时关闭它是安全的。
	rr := &archivePlainRangeReader{key: key, size: size, ctx: ctx}
	return &model.Link{RangeReader: rr, ContentLength: size}, nil
}

// create 在缓存中建立条目。若并发下别人已建立，则丢弃本次传入的 base/link。
func (s *archivePlainStore) create(key string, size int64, base model.RangeReaderIF, link *model.Link) error {
	tmpDir := ""
	if conf.Conf != nil {
		tmpDir = conf.Conf.TempDir
	}
	f, err := os.CreateTemp(tmpDir, archivePlainPrefix)
	if err != nil {
		_ = link.Close()
		return err
	}
	tmpPath := f.Name()
	if err := f.Truncate(size); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		_ = link.Close()
		return err
	}
	_ = f.Close()

	now := time.Now()
	entry := &archivePlainEntry{
		path:      tmpPath,
		size:      size,
		base:      base,
		link:      link,
		chunks:    make([]bool, (size+archivePlainChunkSize-1)/archivePlainChunkSize),
		inflight:  make(map[int]chan struct{}),
		createdAt: now,
		expiresAt: now.Add(archivePlainTTL),
	}
	s.mu.Lock()
	if _, ok := s.entries[key]; ok {
		s.mu.Unlock()
		// 文件 I/O 放到锁外，避免 Windows 上 os.Remove 阻塞持锁导致死锁。
		_ = os.Remove(tmpPath)
		_ = link.Close()
		return nil
	}
	s.entries[key] = entry
	s.bytes += size
	var cleanups []archivePlainCleanup
	s.enforceLimitLocked(key, &cleanups)
	s.mu.Unlock()
	applyArchivePlainCleanups(cleanups)
	return nil
}

func (s *archivePlainStore) startSweeper() {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.mu.Unlock()
	go func() {
		ticker := time.NewTicker(archivePlainSweepEvery)
		defer ticker.Stop()
		for range ticker.C {
			s.sweep()
		}
	}()
}

// archivePlainCleanup 记录淘汰条目需要在锁外完成的 I/O。
type archivePlainCleanup struct {
	path string
	link *model.Link
}

// applyArchivePlainCleanups 在解锁后删除缓存文件并关闭底层链接。文件 I/O 绝不能
// 在持有 s.mu 时进行：Windows 上 os.Remove 可能因文件被占用而阻塞，持锁会连带
// 卡死所有等待该锁的 goroutine。
func applyArchivePlainCleanups(cleanups []archivePlainCleanup) {
	for _, c := range cleanups {
		_ = os.Remove(c.path)
		if c.link != nil {
			_ = c.link.Close()
		}
	}
}

func (s *archivePlainStore) sweep() {
	var cleanups []archivePlainCleanup
	s.mu.Lock()
	now := time.Now()
	for key, e := range s.entries {
		if now.After(e.expiresAt) && e.readers == 0 && len(e.inflight) == 0 {
			s.removeLocked(key, &cleanups)
		}
	}
	s.mu.Unlock()
	applyArchivePlainCleanups(cleanups)
}

// removeLocked 调用方必须持有 s.mu；只改内存，把需要清理的 I/O 追加到 cleanups。
func (s *archivePlainStore) removeLocked(key string, cleanups *[]archivePlainCleanup) {
	e, ok := s.entries[key]
	if !ok {
		return
	}
	delete(s.entries, key)
	s.bytes -= e.size
	*cleanups = append(*cleanups, archivePlainCleanup{path: e.path, link: e.link})
}

// enforceLimitLocked 按创建时间从旧到新淘汰空闲条目。
// protected 是本次刚创建、马上要用的条目，永不淘汰它；避免超大包刚建就被自己淘汰。
func (s *archivePlainStore) enforceLimitLocked(protected string, cleanups *[]archivePlainCleanup) {
	for s.bytes > archivePlainMaxBytes {
		var oldestKey string
		var oldest time.Time
		found := false
		for key, e := range s.entries {
			if key == protected || e.readers > 0 || len(e.inflight) > 0 {
				continue
			}
			if !found || e.createdAt.Before(oldest) {
				oldestKey, oldest, found = key, e.createdAt, true
			}
		}
		if !found {
			return // 剩下的都在用，下次再淘汰
		}
		s.removeLocked(oldestKey, cleanups)
	}
}

type archivePlainRangeReader struct {
	key  string
	size int64
	ctx  context.Context // 仅用于响应等待时的取消，不用于底层块拉取
}

// 明文块缓存跨请求共享：底层块拉取不能被某个 /ae 请求的取消打断，
// 否则翻页/退出会让正在拉取的块失败，其它等待请求被迫重拉，形成
// "context canceled" 连锁。因此块拉取用独立后台 context + 超时。
const (
	archivePlainFetchTimeout = 180 * time.Second
	archivePlainFetchRetries = 2
)

func backgroundFetchCtx(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), archivePlainFetchTimeout)
}

// fetchSegment 从底层拉取 [start, end) 写入稀疏文件。end 已按文件大小收敛。
// 失败时做退避重试；只有全部尝试都失败才把错误返回给等待中的 /ae 请求。
func (r *archivePlainRangeReader) fetchSegment(e *archivePlainEntry, start, end int64) error {
	var lastErr error
	for attempt := 0; attempt <= archivePlainFetchRetries; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 500 * time.Millisecond)
		}
		started := time.Now()
		lastErr = r.fetchOnce(e, start, end)
		elapsed := time.Since(started).Round(time.Millisecond)
		if lastErr == nil {
			log.Debugf("archive plaintext fetch [%d,%d) ok in %s (attempt %d)",
				start, end, elapsed, attempt)
			return nil
		}
		log.Warnf("archive plaintext fetch [%d,%d) attempt %d failed after %s: %v",
			start, end, attempt, elapsed, lastErr)
	}
	return lastErr
}

// fetchOnce 执行一次完整拉取：取 range reader → 读入内存 → 落稀疏文件。
func (r *archivePlainRangeReader) fetchOnce(e *archivePlainEntry, start, end int64) error {
	fetchCtx, cancel := backgroundFetchCtx(r.ctx)
	defer cancel()
	rc, err := e.base.RangeRead(fetchCtx, http_range.Range{Start: start, Length: end - start})
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	_, copyErr := utils.CopyWithBuffer(&buf, rc)
	closeErr := rc.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if int64(buf.Len()) != end-start {
		return fmt.Errorf("archive plaintext short read: got %d want %d", buf.Len(), end-start)
	}
	f, err := os.OpenFile(e.path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteAt(buf.Bytes(), start)
	return err
}

type chunkSegment struct{ start, end int64 }

// fetchChunks 拉取指定的块索引集合：合并连续块、切分巨段、并发拉取、写稀疏文件，
// 并把结果标记到 e.chunks。被前台 RangeRead 与后台顺序预取共用。
// 返回时已更新 inflight（删除本次 claimed 的项并 close 通道）。
// 调用方需保证 idxs 已按升序排列且本次已登记为 inflight；函数内部不加锁操作 claimed，
// 但在更新 e.chunks/inflight 时会加锁。
func (r *archivePlainRangeReader) fetchChunks(e *archivePlainEntry, idxs []int) error {
	if len(idxs) == 0 {
		return nil
	}
	// 合并连续块，减少远端请求次数；idxs 由小到大生成，天然有序。
	var segments []chunkSegment
	for _, idx := range idxs {
		cs := int64(idx) * archivePlainChunkSize
		ce := cs + archivePlainChunkSize
		if ce > e.size {
			ce = e.size
		}
		if n := len(segments); n > 0 && segments[n-1].end == cs {
			segments[n-1].end = ce
		} else {
			segments = append(segments, chunkSegment{cs, ce})
		}
	}
	// 连续块合并后会形成 40MB+ 的巨段，必须再切成 4MiB 分片，
	// 否则 8 并发只有一个 goroutine 在跑，实测串行拉整包要 150s。
	segments = splitLargeSegments(segments, archivePlainMaxSegmentSize)
	fetchErr := error(nil)
	var fetchMu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, archivePlainFetchConcurrency)
	for _, seg := range segments {
		wg.Add(1)
		go func(s chunkSegment) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if err := r.fetchSegment(e, s.start, s.end); err != nil {
				fetchMu.Lock()
				if fetchErr == nil {
					fetchErr = err
				}
				fetchMu.Unlock()
			}
		}(seg)
	}
	wg.Wait()
	archivePlains.mu.Lock()
	for _, idx := range idxs {
		ch := e.inflight[idx]
		if fetchErr == nil {
			e.chunks[idx] = true
		}
		delete(e.inflight, idx)
		if ch != nil {
			close(ch)
		}
	}
	e.expiresAt = time.Now().Add(archivePlainTTL)
	archivePlains.mu.Unlock()
	return fetchErr
}

// prefetchNextChunks 在当前读取位置之后，后台顺序预取若干块。
// 目的：查看当前块时提前把后续块拉好，翻到新块时直接命中本地缓存。
// 每次翻页都会调用，窗口始终领先当前位置 N 块；已缓存或已在 inflight 的块
// 自动跳过，因此重复调用不会重复拉取，只会把新进入窗口的块补进来。
// 预取失败静默（前台读取不受影响）。
func (r *archivePlainRangeReader) prefetchNextChunks(e *archivePlainEntry, last int64) {
	if archivePlainPrefetchChunks <= 0 {
		return
	}
	totalChunks := int64(len(e.chunks))
	start := int(last) + 1
	end := start + archivePlainPrefetchChunks - 1
	if int64(end) >= totalChunks {
		end = int(totalChunks) - 1
	}
	if start > end {
		return
	}
	archivePlains.mu.Lock()
	// 登记窗口内尚未缓存、且未在拉取的块；其余自动跳过。
	var idxs []int
	for c := start; c <= end; c++ {
		if e.chunks[c] {
			continue
		}
		if _, waiting := e.inflight[c]; waiting {
			continue
		}
		ch := make(chan struct{})
		e.inflight[c] = ch
		idxs = append(idxs, c)
	}
	archivePlains.mu.Unlock()

	if len(idxs) == 0 {
		return
	}
	go func() {
		_ = r.fetchChunks(e, idxs)
	}()
}

// splitLargeSegments 把超过 maxSize 的连续 segment 切成多段，让并发拉取真正生效。
// 连续块合并后可能形成 40MB+ 单段，此时并发形同虚设，实测串行要 150s。
func splitLargeSegments(segments []chunkSegment, maxSize int64) []chunkSegment {
	if maxSize <= 0 {
		return segments
	}
	out := make([]chunkSegment, 0, len(segments))
	for _, s := range segments {
		for s.end-s.start > maxSize {
			out = append(out, chunkSegment{start: s.start, end: s.start + maxSize})
			s.start += maxSize
		}
		if s.end > s.start {
			out = append(out, s)
		}
	}
	return out
}

func (r *archivePlainRangeReader) RangeRead(_ context.Context, hr http_range.Range) (io.ReadCloser, error) {
	archivePlains.mu.Lock()
	e, ok := archivePlains.entries[r.key]
	if !ok {
		archivePlains.mu.Unlock()
		return nil, fmt.Errorf("archive plaintext cache entry %s gone", r.key)
	}
	// 立即占用一个 reader，确保整个读取期间条目不会被淘汰。
	e.readers++
	e.expiresAt = time.Now().Add(archivePlainTTL)
	archivePlains.mu.Unlock()
	// 成功返回 section 后由 section.Close 负责归还；这里只覆盖错误路径。
	released := false
	release := func() {
		if released {
			return
		}
		released = true
		archivePlains.mu.Lock()
		if e.readers > 0 {
			e.readers--
		}
		archivePlains.mu.Unlock()
	}

	start := hr.Start
	if start < 0 {
		start = 0
	}
	length := hr.Length
	if length < 0 || start+length > e.size {
		length = e.size - start
	}
	if length <= 0 {
		release()
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	first, last := start/archivePlainChunkSize, (start+length-1)/archivePlainChunkSize

	for {
		var claimed []int
		var waits []chan struct{}
		archivePlains.mu.Lock()
		for c := first; c <= last; c++ {
			idx := int(c)
			if idx >= len(e.chunks) {
				archivePlains.mu.Unlock()
				release()
				return nil, fmt.Errorf("archive plaintext chunk %d out of range", idx)
			}
			if e.chunks[idx] {
				continue
			}
			if ch, waiting := e.inflight[idx]; waiting {
				waits = append(waits, ch)
				continue
			}
			ch := make(chan struct{})
			e.inflight[idx] = ch
			claimed = append(claimed, idx)
		}
		archivePlains.mu.Unlock()

		if len(claimed) > 0 {
			if err := r.fetchChunks(e, claimed); err != nil {
				release()
				return nil, err
			}
		}

		if len(waits) > 0 {
			for _, ch := range waits {
				select {
				case <-ch:
				case <-r.ctx.Done():
					release()
					return nil, r.ctx.Err()
				}
			}
		}

		// 重新确认所有块就绪（等待的块可能拉取失败），否则重试。
		ready := true
		archivePlains.mu.Lock()
		for c := first; c <= last; c++ {
			if !e.chunks[int(c)] {
				ready = false
				break
			}
		}
		archivePlains.mu.Unlock()
		if ready {
			// 每次读取（含缓存命中）都向前滑动预取窗口，翻到新块时直接命中。
			r.prefetchNextChunks(e, last)
			break
		}
	}

	f, err := os.Open(e.path)
	if err != nil {
		release()
		return nil, err
	}
	released = true // 归还责任转移给 section.Close
	log.Debugf("archive plaintext cache: key=%s range=%d+%d", r.key, start, length)
	return &archivePlainSection{
		SectionReader: io.NewSectionReader(f, start, length),
		file:          f,
		key:           r.key,
	}, nil
}

type archivePlainSection struct {
	*io.SectionReader
	file *os.File
	key  string
	once sync.Once
}

func (s *archivePlainSection) Close() error {
	s.once.Do(func() {
		archivePlains.mu.Lock()
		if e, ok := archivePlains.entries[s.key]; ok && e.readers > 0 {
			e.readers--
		}
		archivePlains.mu.Unlock()
		_ = s.file.Close()
	})
	return nil
}

// archivePlainDelete 供测试与失效清理使用。
func archivePlainDelete(key string) {
	var cleanups []archivePlainCleanup
	archivePlains.mu.Lock()
	archivePlains.removeLocked(key, &cleanups)
	archivePlains.mu.Unlock()
	applyArchivePlainCleanups(cleanups)
}
