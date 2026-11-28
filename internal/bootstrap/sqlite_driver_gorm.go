//go:build sqlite_cgo_compat || (linux && (mips || mips64 || mips64le || mipsle || loong64)) || (windows && 386)

package bootstrap

import (
	"strings"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func openSQLite(dsn string) gorm.Dialector {
	// mattn/go-sqlite3（gorm.io/driver/sqlite 底层）用独立参数名设置 busy_timeout；
	// _txlock=immediate 让事务开始即取写锁，减少并发写互锁。
	if !strings.Contains(dsn, "busy_timeout") {
		sep := "?"
		if strings.Contains(dsn, "?") {
			sep = "&"
		}
		dsn += sep + "_busy_timeout=5000&_txlock=immediate"
	}
	return sqlite.Open(dsn)
}
