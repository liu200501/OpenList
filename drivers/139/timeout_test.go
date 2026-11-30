package _139

import (
	"testing"
	"time"
)

func TestPartUploadTimeoutCoversDefaultPartSizes(t *testing.T) {
	// 默认分片 100MiB / 512MiB：固定 5 分钟在上行不足时必然超时，
	// 缩放后的预算必须足够覆盖这些分片在最低上行速度下的传输时间。
	sizes := []int64{100 * 1024 * 1024, 512 * 1024 * 1024}
	for _, size := range sizes {
		got := partUploadTimeout(size)
		needed := time.Duration(size/minUploadThroughput) * time.Second
		if got < needed {
			t.Fatalf("part size %d: timeout %v shorter than required %v", size, got, needed)
		}
	}
}

func TestPartUploadTimeoutScalesForLargeParts(t *testing.T) {
	// 512MiB 分片在最低上行速度下的传输时间远超 5 分钟，必须被放大。
	const size = 512 * 1024 * 1024
	if got := partUploadTimeout(size); got <= uploadRequestTimeout {
		t.Fatalf("large part %d: timeout %v did not scale past the base %v", size, got, uploadRequestTimeout)
	}
}

func TestPartUploadTimeoutKeepsBaseForSmallParts(t *testing.T) {
	// 小分片不该因为缩放而被削减到 5 分钟以下。
	if got := partUploadTimeout(1024 * 1024); got != uploadRequestTimeout {
		t.Fatalf("small part should keep base timeout %v, got %v", uploadRequestTimeout, got)
	}
}

func TestPartUploadTimeoutIsMonotonic(t *testing.T) {
	prev := time.Duration(0)
	for size := int64(1024 * 1024); size <= 4*1024*1024*1024; size *= 2 {
		got := partUploadTimeout(size)
		if got < prev {
			t.Fatalf("timeout shrank as part grew: size=%d got=%v prev=%v", size, got, prev)
		}
		prev = got
	}
}