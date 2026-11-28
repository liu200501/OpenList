//go:build !sqlite_cgo_compat && !(linux && (mips || mips64 || mips64le || mipsle || loong64)) && !(windows && 386)

package bootstrap

import (
	"strings"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func openSQLite(dsn string) gorm.Dialector {
	return sqlite.Open(buildSQLiteDSN(dsn))
}

// buildSQLiteDSN 为 modernc/sqlite（glebarez 底层）补充并发写相关参数。
// _pragma 传 PRAGMA：busy_timeout 让并发写在遇锁时等待而非立刻 SQLITE_BUSY；
// _txlock=immediate 让事务开始即取写锁，避免读事务升级写锁时与其它写互锁。
func buildSQLiteDSN(dsn string) string {
	if strings.Contains(dsn, "busy_timeout") {
		return dsn
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	return dsn + sep + "_pragma=busy_timeout(5000)&_txlock=immediate"
}
