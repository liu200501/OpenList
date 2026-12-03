package crypt

import (
	"context"
	stdpath "path"
	"strings"
	"sync"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/fs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/pkg/singleflight"
)

// .thumbnails 目录索引短 TTL 缓存。
//
// crypt.List 每次列目录都要列一次底层 .thumbnails 建「明文名→webp」映射，
// HasThumbnails 又要列一次。这里把结果缓存 30 秒并按底层目录路径共享，
// 两次调用合并为一次，且刷新目录时强制失效。
const thumbIndexTTL = 30 * time.Second

type thumbIndex struct {
	byName   map[string]model.Obj // 明文名(不含 .webp) -> webp 对象
	hasValid bool
	expireAt time.Time
}

var thumbIndexCache = struct {
	sync.Mutex
	items map[string]*thumbIndex
}{items: make(map[string]*thumbIndex)}

var thumbIndexG singleflight.Group[thumbIndex]

func thumbIndexInvalidate(dirRemotePath string) {
	thumbIndexCache.Lock()
	delete(thumbIndexCache.items, dirRemotePath)
	thumbIndexCache.Unlock()
}

// listThumbIndex 返回某底层目录下 .thumbnails 的索引（带 TTL 缓存 + singleflight）。
// refresh=true 时跳过缓存并重建。
func (d *Crypt) listThumbIndex(ctx context.Context, dirRemotePath string, refresh bool) thumbIndex {
	dirRemotePath = stdpath.Clean(dirRemotePath)
	if refresh {
		thumbIndexInvalidate(dirRemotePath)
	} else {
		thumbIndexCache.Lock()
		if e, ok := thumbIndexCache.items[dirRemotePath]; ok && time.Now().Before(e.expireAt) {
			out := *e
			thumbIndexCache.Unlock()
			return out
		}
		thumbIndexCache.Unlock()
	}
	idx, _, _ := thumbIndexG.Do(dirRemotePath, func() (thumbIndex, error) {
		if !refresh {
			thumbIndexCache.Lock()
			if e, ok := thumbIndexCache.items[dirRemotePath]; ok && time.Now().Before(e.expireAt) {
				out := *e
				thumbIndexCache.Unlock()
				return out, nil
			}
			thumbIndexCache.Unlock()
		}
		built := thumbIndex{byName: make(map[string]model.Obj)}
		children, err := fs.List(ctx, d.thumbnailDirUnder(dirRemotePath),
			&fs.ListArgs{NoLog: true, SkipHook: true})
		if err == nil {
			for _, child := range children {
				if child.IsDir() {
					continue
				}
				plain := child.GetName()
				if model.GetObjMask(child)&model.Virtual == 0 {
					if decrypted, err := d.cipher.DecryptFileName(model.UnwrapObjName(child).GetName()); err == nil {
						plain = decrypted
					}
				}
				if strings.HasSuffix(plain, thumbnailExt) {
					built.byName[strings.TrimSuffix(plain, thumbnailExt)] = child
					built.hasValid = true
				}
			}
		}
		built.expireAt = time.Now().Add(thumbIndexTTL)
		thumbIndexCache.Lock()
		thumbIndexCache.items[dirRemotePath] = &built
		thumbIndexCache.Unlock()
		return built, nil
	})
	return idx
}
