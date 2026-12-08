package bootstrap

import (
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
)

func TestPartitionStoragesSkipsDisabled(t *testing.T) {
	storages := []model.Storage{
		{ID: 1, MountPath: "/enabled-a"},
		{ID: 2, MountPath: "/disabled-a", Disabled: true},
		{ID: 3, MountPath: "/enabled-b", Driver: "Local"},
		{ID: 4, MountPath: "/disabled-b", Disabled: true},
	}

	enabled, disabled := partitionStorages(storages)

	if len(enabled) != 2 {
		t.Fatalf("expected 2 enabled storages, got %d", len(enabled))
	}
	if len(disabled) != 2 {
		t.Fatalf("expected 2 disabled mount paths, got %d", len(disabled))
	}
	if enabled[0].ID != 1 || enabled[1].ID != 3 {
		t.Fatalf("unexpected enabled storages: %+v", enabled)
	}
	if disabled[0] != "/disabled-a" || disabled[1] != "/disabled-b" {
		t.Fatalf("unexpected disabled paths: %+v", disabled)
	}
}

func TestSplitReferenceStoragesWithoutRefRemarkIsNormal(t *testing.T) {
	// 没有 ref:/ remark 时，即使驱动实现了 driver.Reference 也不需要依赖别的存储。
	storages := []model.Storage{
		{MountPath: "/plain", Remark: "normal remark"},
		{MountPath: "/with-ref", Remark: "ref:/target"},
	}

	normal, references := splitReferenceStorages(storages)

	// 测试环境通常没有注册驱动，凡取不到构造器的都按普通存储处理。
	if len(normal)+len(references) != len(storages) {
		t.Fatalf("storages lost during split: %d + %d != %d", len(normal), len(references), len(storages))
	}
	if len(normal) != len(storages) {
		t.Fatalf("expected all storages to be loaded normally without a registered reference driver, got normal=%d references=%d", len(normal), len(references))
	}
}
