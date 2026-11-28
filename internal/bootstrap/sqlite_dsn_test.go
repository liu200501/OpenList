//go:build !sqlite_cgo_compat && !(linux && (mips || mips64 || mips64le || mipsle || loong64)) && !(windows && 386)

package bootstrap

import (
	"strings"
	"testing"
)

// 验证 openSQLite 追加的 busy_timeout / txlock 参数格式正确，
// 既能拼接到已有 query（?a=b）之后，也能用于裸 DSN。
func TestOpenSQLiteDSNParams(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		wantAll []string
	}{
		{
			name:    "appended after existing query",
			in:      "data/data.db?_journal=WAL&_vacuum=incremental",
			wantAll: []string{"_journal=WAL", "_vacuum=incremental", "_pragma=busy_timeout(5000)", "_txlock=immediate"},
		},
		{
			name:    "appended to bare dsn",
			in:      "data/data.db",
			wantAll: []string{"?_pragma=busy_timeout(5000)", "_txlock=immediate"},
		},
		{
			name:    "no duplicate when already present",
			in:      "data/data.db?_pragma=busy_timeout(8000)",
			wantAll: []string{"_pragma=busy_timeout(8000)"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// 用一个辅助函数复现 openSQLite 的 DSN 拼装逻辑（驱动对象本身无需真正连库）。
			got := buildSQLiteDSN(tt.in)
			for _, want := range tt.wantAll {
				if !strings.Contains(got, want) {
					t.Fatalf("dsn = %q, want to contain %q", got, want)
				}
			}
			if strings.Count(got, "busy_timeout") != 1 {
				t.Fatalf("dsn = %q, want exactly one busy_timeout", got)
			}
		})
	}
}
