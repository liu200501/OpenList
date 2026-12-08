package bootstrap

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
)

const (
	// storageLoadWorkers 限制启动阶段同时初始化的存储数量。
	// 串行加载会被单个慢驱动（离线局域网设备、被风控的网盘）整体拖住，
	// 并发太高又容易把网盘或小主机的连接数打满，4 是一个折中值。
	storageLoadWorkers = 4

	// storageLoadBudget 是单个存储在启动阶段的等待上限。
	// 超时后不再阻塞「存储加载完成」信号，初始化仍在后台继续，
	// 完成后照常注册到内存；这样坏掉的存储不会再让整个启动卡几分钟。
	storageLoadBudget = 30 * time.Second
)

func LoadStorages() {
	// 取全量存储后自行过滤，而不是直接用 GetEnabledStorages：
	// 这样能确认并记录「哪些禁用存储被跳过」，也避免 SQL 过滤口径变化后
	// 禁用存储被意外实例化、发起网络请求。
	storages, _, err := db.GetStorages(1, -1)
	if err != nil {
		utils.Log.Fatalf("failed get storages: %+v", err)
	}
	enabled, disabled := partitionStorages(storages)
	if len(disabled) > 0 {
		utils.Log.Infof("skip %d disabled storage(s) at startup: %s", len(disabled), strings.Join(disabled, ", "))
	}
	go func(enabled []model.Storage) {
		loadEnabledStorages(enabled)
		conf.SendStoragesLoadedSignal()
	}(enabled)
}

func partitionStorages(storages []model.Storage) (enabled []model.Storage, disabledMountPaths []string) {
	for i := range storages {
		if storages[i].Disabled {
			disabledMountPaths = append(disabledMountPaths, storages[i].MountPath)
			continue
		}
		enabled = append(enabled, storages[i])
	}
	return enabled, disabledMountPaths
}

// loadEnabledStorages 先并发加载彼此独立的存储，再串行加载引用型存储。
// 引用型存储（remark 为 ref:/ 且驱动实现了 driver.Reference，例如 139 分享）
// 需要被引用存储已经在内存里，不能和它们同时初始化。
func loadEnabledStorages(storages []model.Storage) {
	started := time.Now()
	normal, references := splitReferenceStorages(storages)

	loadStoragesConcurrently(normal)
	for i := range references {
		loadStorageWithBudget(references[i])
	}

	utils.Log.Infof("storage loading finished in %s: %d enabled, %d reference deferred",
		time.Since(started).Round(time.Millisecond),
		len(storages), len(references))
}

func splitReferenceStorages(storages []model.Storage) (normal, references []model.Storage) {
	for i := range storages {
		if storageNeedsReference(storages[i]) {
			references = append(references, storages[i])
			continue
		}
		normal = append(normal, storages[i])
	}
	return normal, references
}

// storageNeedsReference 判断该存储是否会走 initStorage 里的 ref:/ 分支：
// 只有 remark 以 ref:/ 开头、且驱动实现了 driver.Reference 时才依赖别的存储。
func storageNeedsReference(storage model.Storage) bool {
	if !strings.HasPrefix(strings.TrimSpace(storage.Remark), "ref:/") {
		return false
	}
	driverNew, err := op.GetDriver(storage.Driver)
	if err != nil {
		return false
	}
	_, ok := driverNew().(driver.Reference)
	return ok
}

func loadStoragesConcurrently(storages []model.Storage) {
	if len(storages) == 0 {
		return
	}
	sem := make(chan struct{}, storageLoadWorkers)
	var wg sync.WaitGroup
	for i := range storages {
		sem <- struct{}{}
		wg.Add(1)
		go func(storage model.Storage) {
			defer wg.Done()
			defer func() { <-sem }()
			loadStorageWithBudget(storage)
		}(storages[i])
	}
	wg.Wait()
}

// loadStorageWithBudget 在后台初始化存储，但最多只等 storageLoadBudget。
// 超时只影响「我们还要不要继续等」，初始化本身不会被打断。
func loadStorageWithBudget(storage model.Storage) {
	started := time.Now()
	done := make(chan error, 1)
	go func() {
		done <- op.LoadStorage(context.Background(), storage)
	}()

	select {
	case err := <-done:
		if err != nil {
			utils.Log.Errorf("failed load storage: [%s], driver: [%s], err: %v",
				storage.MountPath, storage.Driver, err)
			return
		}
		utils.Log.Infof("success load storage: [%s], driver: [%s], order: [%d], cost: [%s]",
			storage.MountPath, storage.Driver, storage.Order, time.Since(started).Round(time.Millisecond))
	case <-time.After(storageLoadBudget):
		utils.Log.Warnf("storage [%s] (driver: [%s]) is still initializing after %s, startup continues without waiting; it will register once finished",
			storage.MountPath, storage.Driver, storageLoadBudget)
	}
}
