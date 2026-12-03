package crypt

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	"github.com/OpenListTeam/OpenList/v4/pkg/singleflight"
	"github.com/disintegration/imaging"
	_ "golang.org/x/image/webp" // 注册 webp 解码器，支持 webp 原图
)

const (
	// 临时缩略图只服务网格预览，超过该大小的原图跳过，避免把超大图整张读进内存。
	imageThumbMaxSourceSize = 32 << 20 // 32 MiB
	imageThumbCacheMaxBytes = 64 << 20 // 内存缓存总上限
)

// imageThumbG 去重同一张图的临时缩略图生成。
var imageThumbG singleflight.Group[[]byte]

// imageThumbCache 缓存临时缩略图字节，避免网格滚动时反复解码。
type imageThumbCacheEntry struct {
	data []byte
	size int
}

var imageThumbCache = struct {
	sync.Mutex
	items map[string]imageThumbCacheEntry
	bytes int
}{items: make(map[string]imageThumbCacheEntry)}

func imageThumbCacheKey(id uint, path string, width int) string {
	return fmt.Sprintf("%d|%s|%d", id, path, width)
}

func imageThumbCacheGet(key string) ([]byte, bool) {
	imageThumbCache.Lock()
	defer imageThumbCache.Unlock()
	e, ok := imageThumbCache.items[key]
	return e.data, ok
}

func imageThumbCachePut(key string, data []byte) {
	imageThumbCache.Lock()
	defer imageThumbCache.Unlock()
	size := len(data)
	if size > imageThumbCacheMaxBytes {
		return
	}
	for imageThumbCache.bytes+size > imageThumbCacheMaxBytes && len(imageThumbCache.items) > 0 {
		// 简单 FIFO：随便淘汰一个（map 无序），缩略图可随时重建。
		for k, e := range imageThumbCache.items {
			delete(imageThumbCache.items, k)
			imageThumbCache.bytes -= e.size
			break
		}
	}
	imageThumbCache.items[key] = imageThumbCacheEntry{data: data, size: size}
	imageThumbCache.bytes += size
}

// tempImageThumb 从解密后的 RangeReader 读取图片，缩放为 PNG 缩略图字节。
// 不写入 .thumbnails，只在内存返回。
func tempImageThumb(ctx context.Context, rr model.RangeReaderIF, size int64, width int) ([]byte, error) {
	if width <= 0 {
		width = 256
	}
	if size <= 0 || size > imageThumbMaxSourceSize {
		return nil, fmt.Errorf("image too large or empty for temp thumbnail: %d", size)
	}
	rc, err := rr.RangeRead(ctx, http_range.Range{Start: 0, Length: size})
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	buf, err := io.ReadAll(io.LimitReader(rc, size))
	if err != nil {
		return nil, err
	}
	img, err := imaging.Decode(bytes.NewReader(buf), imaging.AutoOrientation(true))
	if err != nil {
		return nil, err
	}
	thumb := imaging.Resize(img, width, 0, imaging.Lanczos)
	var out bytes.Buffer
	if err := imaging.Encode(&out, thumb, imaging.PNG); err != nil {
		return nil, err
	}
	if out.Len() == 0 {
		return nil, fmt.Errorf("empty thumbnail")
	}
	return out.Bytes(), nil
}

// buildTempImageThumb 带缓存 + singleflight 的临时缩略图入口。
func buildTempImageThumb(ctx context.Context, key string, rr model.RangeReaderIF, size int64, width int) ([]byte, error) {
	if data, ok := imageThumbCacheGet(key); ok {
		return data, nil
	}
	data, err, _ := imageThumbG.Do(key, func() ([]byte, error) {
		if data, ok := imageThumbCacheGet(key); ok {
			return data, nil
		}
		b, err := tempImageThumb(ctx, rr, size, width)
		if err != nil {
			return nil, err
		}
		imageThumbCachePut(key, b)
		return b, nil
	})
	return data, err
}

// wrappedThumbLink 把缩略图字节包装成可直接返回的 Link。
func wrappedThumbLink(data []byte) *model.Link {
	rr := stream.RangeReaderFunc(func(ctx context.Context, hr http_range.Range) (io.ReadCloser, error) {
		start := hr.Start
		if start < 0 {
			start = 0
		}
		length := hr.Length
		if length < 0 || start+length > int64(len(data)) {
			length = int64(len(data)) - start
		}
		if length <= 0 {
			return io.NopCloser(bytes.NewReader(nil)), nil
		}
		return io.NopCloser(bytes.NewReader(data[start : start+length])), nil
	})
	return &model.Link{
		RangeReader:   rr,
		ContentLength: int64(len(data)),
		Header:        http.Header{"Content-Type": []string{"image/png"}},
	}
}
