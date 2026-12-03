package op

import (
	"context"
	"path"
	"strings"
	"sync"

	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	gocache "github.com/OpenListTeam/go-cache"
)

// 归档成员索引缓存。
//
// 归档 meta（含目录树）本身已经由 archiveMetaCache 缓存。这里把它扁平化成
// 「成员路径 -> 大小」索引并独立缓存，供 /ae 单成员预览在真正解压前快速判断
// 成员是否存在：不存在的成员立即失败，不再触发 Link + 远端 Range + 解密 +
// 中央目录解析这一整套昂贵链路（crypt + 云端盘尤其明显）。
//
// 注意：archive/zip 等标准库不暴露成员的压缩数据偏移，跨请求复用解析出的
// *zip.Reader 会绑定已关闭的 stream，不安全。因此这里只缓存「存在性/大小」
// 元数据，真正的解压仍由 tool.Extract 完成（结果另有 extract_cache 兜底）。
var archiveMemberIndex = gocache.NewMemCache(gocache.WithShards[map[string]int64](64))

var memberIndexBuild sync.Mutex

// archiveMemberIndexKey 与 archiveMetaCache 的 key 保持一致，便于失效同步。
func archiveMemberIndexKey(storage driver.Driver, archivePath string) string {
	return Key(storage, path.Clean(archivePath))
}

// lookupArchiveMember 查询成员是否存在（及其解压后大小）。
// hasIndex=false 表示索引未建立（如驱动提供归档/加密归档无树），调用方应跳过
// 此优化，不能据此判定成员不存在。
func lookupArchiveMember(ctx context.Context, storage driver.Driver, archivePath, innerPath string) (size int64, found bool, hasIndex bool) {
	key := archiveMemberIndexKey(storage, archivePath)
	idx, ok := archiveMemberIndex.Get(key)
	if !ok {
		// 索引未建立：尝试从已缓存的 meta 树构建一次（不主动触发远端解析）。
		meta, mok := archiveMetaCache.Get(key)
		if !mok || meta == nil || meta.GetTree() == nil {
			return 0, false, false
		}
		memberIndexBuild.Lock()
		idx, ok = archiveMemberIndex.Get(key)
		if !ok {
			idx = buildMemberIndex(meta.GetTree())
			archiveMemberIndex.Set(key, idx)
		}
		memberIndexBuild.Unlock()
	}
	clean := strings.TrimPrefix(path.Clean("/"+innerPath), "/")
	v, found := idx[clean]
	return v, found, true
}

func buildMemberIndex(tree []model.ObjTree) map[string]int64 {
	idx := make(map[string]int64)
	var walk func(prefix string, nodes []model.ObjTree)
	walk = func(prefix string, nodes []model.ObjTree) {
		for _, n := range nodes {
			p := strings.TrimPrefix(path.Join(prefix, n.GetName()), "/")
			if len(n.GetChildren()) > 0 {
				walk(p, n.GetChildren())
			} else {
				idx[p] = n.GetSize()
			}
		}
	}
	walk("", tree)
	return idx
}

// invalidateArchiveMemberIndex 在归档 meta 缓存失效时一并清掉成员索引。
func invalidateArchiveMemberIndex(storage driver.Driver, archivePath string) {
	archiveMemberIndex.Del(archiveMemberIndexKey(storage, archivePath))
}
