package webdav

import (
	"context"
	"errors"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
)

func init() {
	// db.Init 内部会跑 AutoMigrate，它读取 conf.Conf.Database.Type，必须先初始化配置。
	conf.Conf = conf.DefaultConfig("data")
	d, err := gorm.Open(sqlite.Open("file:webdav-deadprops?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		panic(err)
	}
	db.Init(d)
}

// 复现真实故障：WebDAV 删除资源时，remove() 回调（文件系统操作）内部
// 驱动可能调用 op.MustSaveDriverStorage → db.Save（自带事务）。
// 旧实现把 remove() 放进 withDeadPropsTransaction 的事务回调里，导致
// 同一连接嵌套 BEGIN → "cannot start a transaction within a transaction"。
// 修复后 remove() 在事务外执行，不应再报嵌套事务错误。
func TestRemoveResourceWithDeadProps_AllowsNestedDBWriteInRemove(t *testing.T) {
	ctx := context.Background()
	path := "/test/nested.txt"

	// 清理可能残留的同路径属性（共享内存库）。
	if err := db.GetDb().Where("path = ?", path).Delete(&model.WebDAVProperty{}).Error; err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if err := db.GetDb().Create(&model.WebDAVProperty{
		Path: path, Namespace: "ns", Name: "prop", InnerXML: []byte("v"),
	}).Error; err != nil {
		t.Fatalf("seed property: %v", err)
	}

	removeCalled := false
	saved := model.Storage{ID: 999001, MountPath: "/nested-write-test", Driver: "Local"}
	// remove 回调内部做一次独立的 db.Save（模拟驱动的 MustSaveDriverStorage）。
	// 若仍在父事务里，这里会得到嵌套事务错误。
	removeErr, txErr := removeResourceWithDeadProps(ctx, path, func() error {
		removeCalled = true
		return db.GetDb().Save(&saved).Error
	})
	if !removeCalled {
		t.Fatal("remove callback was not called")
	}
	if removeErr != nil {
		t.Fatalf("remove failed with nested DB write: %v", removeErr)
	}
	if txErr != nil {
		t.Fatalf("dead-props cleanup failed: %v", txErr)
	}

	var count int64
	if err := db.GetDb().Model(&model.WebDAVProperty{}).Where("path = ?", path).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("dead props not removed: count=%d", count)
	}
}

// remove 失败时不应清理属性（保留语义），且不应把 DB 错误当成嵌套事务错误。
func TestRemoveResourceWithDeadProps_KeepPropsOnRemoveFailure(t *testing.T) {
	ctx := context.Background()
	path := "/test/keep.txt"

	if err := db.GetDb().Where("path = ?", path).Delete(&model.WebDAVProperty{}).Error; err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if err := db.GetDb().Create(&model.WebDAVProperty{
		Path: path, Namespace: "ns", Name: "prop", InnerXML: []byte("v"),
	}).Error; err != nil {
		t.Fatal(err)
	}

	sentinel := errors.New("remove failed")
	removeErr, txErr := removeResourceWithDeadProps(ctx, path, func() error { return sentinel })
	if !errors.Is(removeErr, sentinel) {
		t.Fatalf("removeErr = %v, want sentinel", removeErr)
	}
	if txErr != nil {
		t.Fatalf("unexpected transaction error: %v", txErr)
	}

	var count int64
	if err := db.GetDb().Model(&model.WebDAVProperty{}).Where("path = ?", path).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("props should be kept on remove failure, count=%d", count)
	}
}
