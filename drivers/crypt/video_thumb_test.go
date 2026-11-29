package crypt

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
)

func TestVideoThumbVirtualPath(t *testing.T) {
	got := videoThumbVirtualPath("/movies", "holiday.mp4")
	if got != "/movies/.thumbnails/holiday.mp4.webp" {
		t.Fatalf("unexpected path: %s", got)
	}
}

func TestIsVideoThumbnailTarget(t *testing.T) {
	oldVideos := conf.SlicesMap[conf.VideoTypes]
	conf.SlicesMap[conf.VideoTypes] = []string{"mp4", "mkv"}
	defer func() { conf.SlicesMap[conf.VideoTypes] = oldVideos }()

	cases := []struct {
		name   string
		enable bool
		isDir  bool
		file   string
		want   bool
	}{
		{"video enabled", true, false, "a.mp4", true},
		{"mkv enabled", true, false, "a.mkv", true},
		{"dir skipped", true, true, "a.mp4", false},
		{"disabled", false, false, "a.mp4", false},
		{"image skipped", true, false, "a.jpg", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isVideoThumbnailTarget(tc.enable, tc.isDir, tc.file); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestParseVideoThumbnailPos(t *testing.T) {
	cases := []struct {
		in        string
		wantPct   bool
		wantPos   float64
		wantError bool
	}{
		{"5", false, 5, false},
		{"0", false, 0, false},
		{"1.5", false, 1.5, false},
		{"20%", true, 0.2, false},
		{"", true, 0.2, false}, // 默认 20%
		{"-1", false, 0, true},
		{"120%", true, 0, true},
		{"abc", false, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			d := &Crypt{Addition: Addition{VideoThumbnailPos: tc.in}}
			err := d.parseVideoThumbnailPos()
			if (err != nil) != tc.wantError {
				t.Fatalf("err=%v, wantError=%v", err, tc.wantError)
			}
			if err != nil {
				return
			}
			if d.videoThumbPosIsPercentage != tc.wantPct {
				t.Fatalf("pct=%v want %v", d.videoThumbPosIsPercentage, tc.wantPct)
			}
			if math.Abs(d.videoThumbPos-tc.wantPos) > 1e-9 {
				t.Fatalf("pos=%v want %v", d.videoThumbPos, tc.wantPos)
			}
		})
	}
}

func TestThumbSeekSeconds(t *testing.T) {
	// 纯数字：第 N 秒；超过时长则截断到末尾。
	d := &Crypt{videoThumbPos: 5, videoThumbPosIsPercentage: false}
	ss, err := d.thumbSeekSeconds(100)
	if err != nil || ss != 5 {
		t.Fatalf("seconds: ss=%v err=%v", ss, err)
	}
	ss, err = d.thumbSeekSeconds(3)
	if err != nil || ss != 3 {
		t.Fatalf("clamp to end: ss=%v err=%v", ss, err)
	}

	// 百分比：时长的 N%。
	d = &Crypt{videoThumbPos: 0.2, videoThumbPosIsPercentage: true}
	ss, err = d.thumbSeekSeconds(50)
	if err != nil || math.Abs(ss-10) > 1e-9 {
		t.Fatalf("percentage: ss=%v err=%v", ss, err)
	}
	_, err = d.thumbSeekSeconds(0)
	if err == nil {
		t.Fatal("percentage with unknown duration should fail")
	}
}

func TestVideoThumbVersion(t *testing.T) {
	if videoThumbVersion(nil) != "" {
		t.Fatal("nil should have empty version")
	}
	obj := &model.Object{Size: 1234, Modified: time.Unix(1700000000, 123)}
	v1 := videoThumbVersion(obj)
	if v1 == "" || strings.Count(v1, "-") != 1 {
		t.Fatalf("unexpected version: %s", v1)
	}
	obj.Modified = obj.Modified.Add(time.Nanosecond)
	if videoThumbVersion(obj) == v1 {
		t.Fatal("version did not change with modtime")
	}
}

func TestAppendThumbVersion(t *testing.T) {
	base := "https://example.com/d/.thumbnails/a.webp?sign=xyz"
	versioned := appendThumbVersion(base, "abc-1")
	if versioned != base+"&v=abc-1" {
		t.Fatalf("unexpected versioned url: %s", versioned)
	}
	if appendThumbVersion(base, "") != base {
		t.Fatal("empty version should return base url")
	}
}
