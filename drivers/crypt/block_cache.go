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
	cryptBlockSize    int64 = 64 << 10 // 64 KiB，与 rclone crypt blockDataSize 一致
	cryptBlockMaxBytes      = 128 << 20 // 全局缓存上限 128 MiB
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
	prefetchHeadBytes = 8 << 20  // 首部预取 8MB
	prefetchTailBytes = 1 << 20  // 尾部预取 1MB（MP4 moov 常在末尾）
)

// prefetchOnce 保证每个 Link（每次播放/探测）只启动一次后台预取。
// 预取失败静默忽略：块缓存本身按需拉取，预取只是加速。
func prefetchBlocks(key cryptBlockKey, base model.RangeReaderIF, size int64) {
	prefetch := func(start, end int64) {
		if end > size {
			end = size
		}
		for off := start; off < end; off += cryptBlockSize {
			idx := off / cryptBlockSize
			if _, ok := blockCacheGet(key, idx); ok {
				continue
			}
			blockStart := idx * cryptBlockSize
			blockEnd := blockStart + cryptBlockSize
			if blockEnd > size {
				blockEnd = size
			}
			flightKey := keyString(key, idx)
			_, _, _ = blockFlight.Do(flightKey, func() ([]byte, error) {
				if b, ok := blockCacheGet(key, idx); ok {
					return b, nil
				}
				rc, err := base.RangeRead(context.Background(), http_range.Range{Start: blockStart, Length: blockEnd - blockStart})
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
		}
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
func cachedBlockRangeReader(key cryptBlockKey, base model.RangeReaderIF, size int64) model.RangeReaderIF {
	var once sync.Once
	return stream.RangeReaderFunc(func(ctx context.Context, hr http_range.Range) (io.ReadCloser, error) {
		once.Do(func() { prefetchBlocks(key, base, size) })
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

func keyString(k cryptBlockKey, idx int64) string {
	return strconv.FormatUint(uint64(k.storageID), 10) + "|" + k.path + "|" +
		strconv.FormatInt(k.size, 10) + "|" + strconv.FormatInt(k.modTime, 10) +
		"|" + strconv.FormatInt(idx, 10)
}
