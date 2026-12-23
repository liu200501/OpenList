package crypt

import (
	"bytes"
	"context"
	"io"
	"strconv"
	"sync"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	"github.com/OpenListTeam/OpenList/v4/pkg/singleflight"
)

// 服务端 64KB 明文块缓存。
//
// rclone crypt 以 64KB 为单位加密（每块多 16B header），播放器/转码探测会
// 反复读取相同的明文块。这里在解密后的 64KB 块层做 LRU 缓存：
//   - 重复 Range（如 moov 探测、seek 回看）直接内存命中，避免重复远端请求；
//   - 按固定块边界缓存，不依赖浏览器随机 Range 边界。
//
// 缓存是全局的，key 带存储 ID + 密文路径 + 大小 + mtime，文件变化自动失效。
const (
	cryptBlockSize     int64 = 64 << 10  // 64 KiB，与 rclone crypt blockDataSize 一致
	cryptBlockMaxBytes       = 128 << 20 // 全局缓存上限 128 MiB
)

type cryptBlockKey struct {
	storageID uint
	path      string
	size      int64
	modTime   int64
}

type cryptBlockCacheEntry struct {
	data []byte
	size int
	prev *cryptBlockCacheEntry
	next *cryptBlockCacheEntry
	key  cryptBlockKey
	idx  int64
}

type cryptBlockCache struct {
	mu      sync.Mutex
	entries map[cryptBlockKey]map[int64]*cryptBlockCacheEntry
	lruHead *cryptBlockCacheEntry
	lruTail *cryptBlockCacheEntry
	bytes   int
}

var blockCache = &cryptBlockCache{
	entries: make(map[cryptBlockKey]map[int64]*cryptBlockCacheEntry),
}

var blockFlight singleflight.Group[[]byte]

func blockCacheGet(key cryptBlockKey, idx int64) ([]byte, bool) {
	blockCache.mu.Lock()
	defer blockCache.mu.Unlock()
	byIdx, ok := blockCache.entries[key]
	if !ok {
		return nil, false
	}
	e, ok := byIdx[idx]
	if !ok {
		return nil, false
	}
	blockCache.lruMoveToFront(e)
	return e.data, true
}

func blockCachePut(key cryptBlockKey, idx int64, data []byte) {
	blockCache.mu.Lock()
	defer blockCache.mu.Unlock()
	byIdx, ok := blockCache.entries[key]
	if !ok {
		byIdx = make(map[int64]*cryptBlockCacheEntry)
		blockCache.entries[key] = byIdx
	}
	if e, exists := byIdx[idx]; exists {
		blockCache.lruRemove(e)
		blockCache.bytes -= e.size
	}
	e := &cryptBlockCacheEntry{data: data, size: len(data), key: key, idx: idx}
	byIdx[idx] = e
	blockCache.lruPushFront(e)
	blockCache.bytes += e.size
	for blockCache.bytes > cryptBlockMaxBytes && blockCache.lruTail != nil {
		old := blockCache.lruTail
		blockCache.lruRemove(old)
		blockCache.bytes -= old.size
		if m, ok := blockCache.entries[old.key]; ok {
			delete(m, old.idx)
			if len(m) == 0 {
				delete(blockCache.entries, old.key)
			}
		}
	}
}

func (c *cryptBlockCache) lruPushFront(e *cryptBlockCacheEntry) {
	e.prev = nil
	e.next = c.lruHead
	if c.lruHead != nil {
		c.lruHead.prev = e
	}
	c.lruHead = e
	if c.lruTail == nil {
		c.lruTail = e
	}
}

func (c *cryptBlockCache) lruRemove(e *cryptBlockCacheEntry) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		c.lruHead = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		c.lruTail = e.prev
	}
	e.prev, e.next = nil, nil
}

func (c *cryptBlockCache) lruMoveToFront(e *cryptBlockCacheEntry) {
	if c.lruHead == e {
		return
	}
	c.lruRemove(e)
	c.lruPushFront(e)
}

const (
	prefetchHeadBytes = 8 << 20 // 首部预取 8MB
	prefetchTailBytes = 1 << 20 // 尾部预取 1MB（MP4 moov 常在末尾）
	// 视频专用：把连续缺失块合并请求限制在 4MiB 以内，并流式返回，
	// 避免播放器请求整文件 Range（如 bytes=0-，169MB）时合成单个巨型
	// 远端 RangeRead、等整文件下载完才填缓存，导致起播超时后被判 416。
	videoFetchRunMaxBytes int64 = 4 << 20
)

// prefetchBlocks 后台预取首/尾若干块。
//
// 注意：这里必须走 fetchMissingRuns 的合并请求路径，不能逐块 RangeRead。
// 逐块预取 8MiB 会产生 128 次串行 HTTP 往返，既慢又会和前台的首段请求
// 争抢同一 singleflight key，实测把压缩包首图拖到 14 秒以上。
func prefetchBlocks(key cryptBlockKey, base model.RangeReaderIF, size, maxRunBytes int64) {
	prefetch := func(start, end int64) {
		if end > size {
			end = size
		}
		if end <= start {
			return
		}
		firstIdx := start / cryptBlockSize
		lastIdx := (end - 1) / cryptBlockSize
		fetchMissingRuns(key, base, size, firstIdx, lastIdx, maxRunBytes)
	}
	go func() {
		// 首部 8MB：播放器 probe/moov/首帧通常都在这里。
		prefetch(0, prefetchHeadBytes)
		// 尾部 1MB：moov 在末尾的 MP4，faststart 前的常见布局。
		if size > prefetchHeadBytes {
			tailStart := size - prefetchTailBytes
			if tailStart < prefetchHeadBytes {
				tailStart = prefetchHeadBytes
			}
			prefetch(tailStart, size)
		}
	}()
}

// cachedBlockRangeReader 用块缓存包住解密 RangeReader。
// base 是 crypt.Link 里已经解密好的 RangeReader。
func cachedBlockRangeReader(key cryptBlockKey, base model.RangeReaderIF, size int64, isVideo bool) model.RangeReaderIF {
	var once sync.Once
	var maxRunBytes int64
	if isVideo {
		maxRunBytes = videoFetchRunMaxBytes
	}
	return stream.RangeReaderFunc(func(ctx context.Context, hr http_range.Range) (io.ReadCloser, error) {
		once.Do(func() { prefetchBlocks(key, base, size, maxRunBytes) })
		start := hr.Start
		if start < 0 {
			start = 0
		}
		length := hr.Length
		if length < 0 || start+length > size {
			length = size - start
		}
		if length <= 0 {
			return io.NopCloser(bytes.NewReader(nil)), nil
		}
		end := start + length
		firstBlock := start / cryptBlockSize
		lastBlock := (end - 1) / cryptBlockSize

		if isVideo {
			// 只同步预拉取起始的一段（≤4MiB），让首字节尽快返回；
			// 其余块由流式 reader 按需分段拉取，不再阻塞整个 Range 请求。
			syncEnd := firstBlock + videoFetchRunMaxBytes/cryptBlockSize - 1
			if syncEnd > lastBlock {
				syncEnd = lastBlock
			}
			fetchMissingRuns(key, base, size, firstBlock, syncEnd, maxRunBytes)
			return &cryptBlockStreamReader{
				ctx:      ctx,
				key:      key,
				base:     base,
				size:     size,
				maxRun:   maxRunBytes,
				pos:      start,
				end:      end,
				lastBlock: lastBlock,
			}, nil
		}

		// 先把连续缺失的块合并成较大的远端 Range 一次拉完，避免逐块 64KiB
		// 串行请求。压缩包/大文件顺序读取时，逐块请求会产生上百次 HTTP 往返
		// （实测读 4MiB = 64 次请求，每段要 11~16 秒），合并后次数下降到个位数。
		fetchMissingRuns(key, base, size, firstBlock, lastBlock, 0)

		buf := make([]byte, 0, length)
		for idx := firstBlock; idx <= lastBlock; idx++ {
			blockStart := idx * cryptBlockSize
			blockEnd := blockStart + cryptBlockSize
			if blockEnd > size {
				blockEnd = size
			}
			block, ok := blockCacheGet(key, idx)
			if !ok {
				flightKey := keyString(key, idx)
				_, err, _ := blockFlight.Do(flightKey, func() ([]byte, error) {
					if b, ok := blockCacheGet(key, idx); ok {
						return b, nil
					}
					rc, err := base.RangeRead(ctx, http_range.Range{Start: blockStart, Length: blockEnd - blockStart})
					if err != nil {
						return nil, err
					}
					defer rc.Close()
					b, err := io.ReadAll(rc)
					if err != nil {
						return nil, err
					}
					blockCachePut(key, idx, b)
					return b, nil
				})
				if err != nil {
					return nil, err
				}
				block, ok = blockCacheGet(key, idx)
				if !ok {
					return nil, io.ErrUnexpectedEOF
				}
			}
			// 截取本块中请求覆盖的部分。
			lo := start - blockStart
			if lo < 0 {
				lo = 0
			}
			hi := end - blockStart
			if hi > int64(len(block)) {
				hi = int64(len(block))
			}
			if hi > cryptBlockSize {
				hi = cryptBlockSize
			}
			if hi > lo {
				buf = append(buf, block[lo:hi]...)
			}
		}
		return io.NopCloser(bytes.NewReader(buf)), nil
	})
}

// cryptBlockStreamReader 按块流式读取视频 Range：读到缺失块时只拉一小段
// （≤4MiB）并立即写缓存，不一次性组装整个请求长度的缓冲区。
type cryptBlockStreamReader struct {
	ctx       context.Context
	key       cryptBlockKey
	base      model.RangeReaderIF
	size      int64
	maxRun    int64
	pos       int64
	end       int64
	lastBlock int64
}

func (r *cryptBlockStreamReader) Read(p []byte) (int, error) {
	if r.pos >= r.end {
		return 0, io.EOF
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	idx := r.pos / cryptBlockSize
	blockStart := idx * cryptBlockSize
	lo := r.pos - blockStart
	if _, ok := blockCacheGet(r.key, idx); !ok {
		segEnd := idx + r.maxRun/cryptBlockSize - 1
		if segEnd > r.lastBlock {
			segEnd = r.lastBlock
		}
		fetchMissingRuns(r.key, r.base, r.size, idx, segEnd, r.maxRun)
	}
	block, ok := blockCacheGet(r.key, idx)
	if !ok {
		return 0, io.ErrUnexpectedEOF
	}
	hi := int64(len(block))
	if hi > cryptBlockSize {
		hi = cryptBlockSize
	}
	if hi > r.end-blockStart {
		hi = r.end - blockStart
	}
	available := hi - lo
	if available <= 0 {
		return 0, io.ErrUnexpectedEOF
	}
	if int64(len(p)) < available {
		available = int64(len(p))
	}
	n := copy(p, block[lo:lo+available])
	r.pos += int64(n)
	return n, nil
}

func (r *cryptBlockStreamReader) Close() error { return nil }

// keyString 生成块级 singleflight key。
func keyString(k cryptBlockKey, idx int64) string {
	return strconv.FormatUint(uint64(k.storageID), 10) + "|" + k.path + "|" +
		strconv.FormatInt(k.size, 10) + "|" + strconv.FormatInt(k.modTime, 10) +
		"|" + strconv.FormatInt(idx, 10)
}

// fetchMissingRuns 扫描 [firstBlock, lastBlock] 区间内所有未缓存的块，把连续缺失的
// 块合并成远端 RangeRead，拉回来后再按 64KiB 拆开写入块缓存。
// maxRunBytes > 0 时，单段合并长度不超过该值（视频场景避免巨型 Range）。
//
// 动机：原有逻辑对每个块单独 RangeRead，读 4MiB 需要 64 次串行 HTTP 往返；
// 在 139 这类高延迟直链上单次约 200ms，累计就是 11~16 秒。合并后同样 4MiB
// 只需 1 次请求，往返开销从 O(块数) 降到 O(连续段数)。
func fetchMissingRuns(key cryptBlockKey, base model.RangeReaderIF, size, firstBlock, lastBlock, maxRunBytes int64) {
	idx := firstBlock
	maxRunBlocks := int64(0)
	if maxRunBytes > 0 {
		maxRunBlocks = maxRunBytes / cryptBlockSize
		if maxRunBlocks < 1 {
			maxRunBlocks = 1
		}
	}
	for idx <= lastBlock {
		// 跳过已缓存的块，找到缺失起点。
		if _, ok := blockCacheGet(key, idx); ok {
			idx++
			continue
		}
		runStart := idx
		// 合并后续连续缺失的块。
		for idx+1 <= lastBlock {
			if _, ok := blockCacheGet(key, idx+1); ok {
				break
			}
			idx++
			if maxRunBlocks > 0 && idx-runStart+1 >= maxRunBlocks {
				break
			}
		}
		runEnd := idx // 含

		startOff := runStart * cryptBlockSize
		endOff := (runEnd + 1) * cryptBlockSize
		if endOff > size {
			endOff = size
		}
		if endOff <= startOff {
			idx++
			continue
		}
		// 用 runStart 的 flight key 保证同一段并发只拉一次。
		flightKey := keyString(key, runStart)
		_, _, _ = blockFlight.Do(flightKey, func() ([]byte, error) {
			// 进入临界区后复查：可能已被其它请求填好。
			missing := false
			for i := runStart; i <= runEnd; i++ {
				if _, ok := blockCacheGet(key, i); !ok {
					missing = true
					break
				}
			}
			if !missing {
				return nil, nil
			}
			rc, err := base.RangeRead(context.Background(), http_range.Range{
				Start:  startOff,
				Length: endOff - startOff,
			})
			if err != nil {
				return nil, err
			}
			defer rc.Close()
			data, err := io.ReadAll(rc)
			if err != nil {
				return nil, err
			}
			if int64(len(data)) != endOff-startOff {
				return nil, io.ErrUnexpectedEOF
			}
			// 按块拆开写缓存。
			for i := runStart; i <= runEnd; i++ {
				bs := (i - runStart) * cryptBlockSize
				be := bs + cryptBlockSize
				if be > int64(len(data)) {
					be = int64(len(data))
				}
				if bs >= int64(len(data)) || be <= bs {
					break
				}
				blockCachePut(key, i, data[bs:be])
			}
			return nil, nil
		})
		idx = runEnd + 1
	}
}
