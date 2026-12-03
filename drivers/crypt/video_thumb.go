package crypt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	stdpath "path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/fs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	"github.com/OpenListTeam/OpenList/v4/pkg/singleflight"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	ffmpeg "github.com/u2takey/ffmpeg-go"
	log "github.com/sirupsen/logrus"
)

const (
	// videoThumbProbeTimeout limits how long ffprobe may spend reading one video.
	videoThumbProbeTimeout = 15 * time.Second
	// videoThumbListTimeout keeps a single list request from stalling on a slow remote.
	videoThumbListTimeout = 60 * time.Second
)

// videoThumbG deduplicates concurrent generation for the same virtual thumbnail path.
var videoThumbG singleflight.Group[model.Obj]

// videoThumbQueued 记录已经投递到后台生成的缩略图，避免每次 List 都重复起 goroutine。
// key 与 ensureVideoThumbnail 相同：storageID|virtualPath；生成结束后清理，失败也清理，
// 以便下次列目录可以重试。
var videoThumbQueued sync.Map

// videoThumbVirtualPath returns the virtual plaintext path of a video's webp.
func videoThumbVirtualPath(reqDir, name string) string {
	return stdpath.Join(reqDir, thumbnailDirName, name+thumbnailExt)
}

// parseVideoThumbnailPos 解析取帧位置配置：
//   - "20%" -> 视频时长的 20%（videoThumbPosIsPercentage=true, videoThumbPos=0.2）
//   - "5"   -> 第 5 秒
//   - 空值  -> 默认 "20%"
func (d *Crypt) parseVideoThumbnailPos() error {
	s := d.VideoThumbnailPos
	if s == "" {
		s = "20%"
		d.VideoThumbnailPos = s
	}
	if strings.HasSuffix(s, "%") {
		val, err := strconv.ParseFloat(strings.TrimSuffix(s, "%"), 64)
		if err != nil || val < 0 || val > 100 {
			return fmt.Errorf("invalid video_thumbnail_pos %q: percentage must be a number between 0 and 100", s)
		}
		d.videoThumbPosIsPercentage = true
		d.videoThumbPos = val / 100
		return nil
	}
	val, err := strconv.ParseFloat(s, 64)
	if err != nil || val < 0 {
		return fmt.Errorf("invalid video_thumbnail_pos %q: seconds must be a non-negative number", s)
	}
	d.videoThumbPosIsPercentage = false
	d.videoThumbPos = val
	return nil
}

// thumbSeekSeconds 根据配置和视频时长算出实际取帧位置（秒）。
func (d *Crypt) thumbSeekSeconds(duration float64) (float64, error) {
	if d.videoThumbPosIsPercentage {
		if duration <= 0 {
			return 0, errors.New("cannot resolve percentage position: unknown video duration")
		}
		return duration * d.videoThumbPos, nil
	}
	// 纯秒数：超出时长时取末尾，避免 ffmpeg 取不到帧。
	if duration > 0 && d.videoThumbPos > duration {
		return duration, nil
	}
	return d.videoThumbPos, nil
}

// ensureVideoThumbnail 在 webp 缺失时生成缩略图，返回可用于 URL 版本号的对象。
// 调用方已确认：缩略图开启、是普通文件、reqDir 是合法虚拟路径。
func (d *Crypt) ensureVideoThumbnail(ctx context.Context, reqDir, name string, obj model.Obj) model.Obj {
	thumbPath := videoThumbVirtualPath(reqDir, name)
	// 不同 crypt 存储可能有相同的虚拟路径，key 必须带上存储 ID。
	key := fmt.Sprintf("%d|%s", d.GetStorage().ID, thumbPath)
	thumbObj, err, _ := videoThumbG.Do(key, func() (model.Obj, error) {
		// 并发请求可能已经生成好了。
		if existing, err := fs.Get(ctx, thumbPath, &fs.GetArgs{NoLog: true}); err == nil {
			return existing, nil
		}
		generated, err := d.generateVideoThumbnail(ctx, reqDir, name, obj, thumbPath)
		if err != nil {
			log.Warnf("[crypt] video thumbnail: generate [%s] failed: %v", thumbPath, err)
			return nil, err
		}
		return generated, nil
	})
	if err != nil {
		return nil // 生成失败不阻断列目录，仍返回原配置 URL
	}
	return thumbObj
}

// ensureVideoThumbnailAsync 只同步探测已存在的 webp；缺失时把生成任务投递到后台，
// 立即返回 nil。列表请求因此不再等待远端下载 + ffprobe + ffmpeg。
//
// 后台任务使用 context.WithoutCancel，避免列目录请求结束（用户翻页/关闭页面）后
// 生成被取消；超时仍由 generateVideoThumbnail 内部的 videoThumbListTimeout 控制。
// videoThumbQueued 保证同一路径只排队一次；任务结束后删除标记，失败下次可重试。
func (d *Crypt) ensureVideoThumbnailAsync(ctx context.Context, reqDir, name string, obj model.Obj) model.Obj {
	thumbPath := videoThumbVirtualPath(reqDir, name)
	if existing, err := fs.Get(ctx, thumbPath, &fs.GetArgs{NoLog: true}); err == nil {
		return existing
	}
	key := fmt.Sprintf("%d|%s", d.GetStorage().ID, thumbPath)
	if _, loaded := videoThumbQueued.LoadOrStore(key, struct{}{}); loaded {
		return nil
	}
	go func() {
		defer videoThumbQueued.Delete(key)
		genCtx := context.WithoutCancel(ctx)
		_, err, _ := videoThumbG.Do(key, func() (model.Obj, error) {
			// 并发请求可能已经生成好了。
			if existing, err := fs.Get(genCtx, thumbPath, &fs.GetArgs{NoLog: true}); err == nil {
				return existing, nil
			}
			return d.generateVideoThumbnail(genCtx, reqDir, name, obj, thumbPath)
		})
		if err != nil {
			log.Warnf("[crypt] video thumbnail: async generate [%s] failed: %v", thumbPath, err)
		}
	}()
	return nil
}

// generateVideoThumbnail 从解密后的视频流取一帧编码为 WEBP，再经 crypt 虚拟路径写回。
func (d *Crypt) generateVideoThumbnail(ctx context.Context, reqDir, name string, obj model.Obj, thumbPath string) (model.Obj, error) {
	genCtx, cancel := context.WithTimeout(ctx, videoThumbListTimeout)
	defer cancel()

	// obj.GetPath() 是底层密文路径，正是 d.Link 需要的入参；
	// d.Link 返回的 RangeReader 内部已解密，是明文视频流。
	link, err := d.Link(genCtx, obj, model.LinkArgs{})
	if err != nil {
		return nil, fmt.Errorf("link video: %w", err)
	}
	defer link.Close()
	if link.RangeReader == nil {
		return nil, errors.New("video link does not support range reader")
	}

	// 先只读取头尾各若干 MB 到稀疏临时文件，绝大多数容器（含 moov 在尾部的 MP4）
	// 用局部数据即可完成时长探测与取帧，避免把整个视频下载落盘。
	// 局部失败时回退到全量落盘，保证兼容性。
	size := obj.GetSize()
	ext := stdpath.Ext(obj.GetName())
	tmp, err := videoPartialTempFile(genCtx, link.RangeReader, size, ext)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
	}()

	webp, frameErr := d.frameFromTemp(tmp.Name())
	// 稀疏文件未覆盖的中部数据会被 ffmpeg 读成黑帧，表现为 webp 异常小；
	// 这类"成功但空白"的结果同样要回退全量，避免写坏缩略图。
	if frameErr == nil && len(webp) < 2048 {
		frameErr = errors.New("suspiciously small webp from partial read")
	}
	if frameErr != nil {
		log.Debugf("[crypt] video thumbnail: partial read failed for [%s], fallback to full: %v", obj.GetName(), frameErr)
		full, ferr := d.videoTempFile(genCtx, link.RangeReader, size, ext)
		if ferr != nil {
			return nil, ferr
		}
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		tmp = full
		webp, frameErr = d.frameFromTemp(tmp.Name())
		if frameErr != nil {
			return nil, frameErr
		}
	}

	thumbDir := stdpath.Join(reqDir, thumbnailDirName)
	streamer := &stream.FileStream{
		Ctx: genCtx,
		Obj: &model.Object{
			Name:     name + thumbnailExt,
			Size:     int64(len(webp)),
			Modified: time.Now(),
		},
		Reader:            bytes.NewReader(webp),
		Mimetype:          "image/webp",
		ForceStreamUpload: true,
	}
	if err := fs.PutDirectly(thumbnailSyncCtx(genCtx), thumbDir, streamer, true); err != nil {
		return nil, fmt.Errorf("write thumbnail: %w", err)
	}
	// 返回刚写入的对象，列表可立即给 URL 加版本号，无需再查一次远端。
	return &model.Object{Path: thumbPath, Size: int64(len(webp)), Modified: time.Now()}, nil
}

// frameFromTemp 从本地临时视频文件探测时长并按配置位置取一帧 WEBP。
func (d *Crypt) frameFromTemp(tmpPath string) ([]byte, error) {
	duration, err := probeVideoDuration(tmpPath)
	if err != nil {
		// 纯秒数定位不依赖时长，探测失败只记 debug 后继续。
		log.Debugf("[crypt] video thumbnail: probe duration [%s] failed: %v", tmpPath, err)
	}
	ss, err := d.thumbSeekSeconds(duration)
	if err != nil {
		return nil, err
	}
	return ffmpegWebpFromFile(tmpPath, ss)
}

// videoPartialTempFile 只读取视频头尾各 videoThumbPartialBytes 到稀疏临时文件：
// 头部覆盖 ftyp/moov 前置信息，尾部覆盖 moov 在末尾的常见 MP4 布局。
// 这样首帧生成不再需要下载整个视频；容器若把关键帧放在中部导致取帧失败，
// 调用方会回退到全量 videoTempFile。
func videoPartialTempFile(ctx context.Context, rr model.RangeReaderIF, size int64, ext string) (*os.File, error) {
	const videoThumbPartialBytes = 4 << 20 // 头尾各 4 MiB
	f, err := os.CreateTemp("", "openlist-video-thumb-*"+ext)
	if err != nil {
		return nil, fmt.Errorf("create temp video: %w", err)
	}
	fail := func(err error) (*os.File, error) {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return nil, err
	}
	if err := f.Truncate(size); err != nil {
		return fail(err)
	}
	copyRange := func(start, length int64) error {
		if start >= size || length <= 0 {
			return nil
		}
		if start+length > size {
			length = size - start
		}
		rc, err := rr.RangeRead(ctx, http_range.Range{Start: start, Length: length})
		if err != nil {
			return err
		}
		defer rc.Close()
		_, err = f.WriteAt(ioReadAll(rc), start)
		return err
	}
	head := int64(videoThumbPartialBytes)
	if size < head {
		head = size
	}
	if err := copyRange(0, head); err != nil {
		return fail(err)
	}
	if size > int64(videoThumbPartialBytes) {
		tailStart := size - int64(videoThumbPartialBytes)
		if tailStart < head {
			tailStart = head
		}
		if err := copyRange(tailStart, size-tailStart); err != nil {
			return fail(err)
		}
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fail(err)
	}
	return f, nil
}

// ioReadAll 读尽 reader（cc 使用独立 helper 便于未来加预算上限）。
func ioReadAll(rc io.Reader) []byte {
	buf, _ := io.ReadAll(rc)
	return buf
}

// videoTempFile 把解密后的分段数据写入临时文件并回到开头。
func (d *Crypt) videoTempFile(ctx context.Context, rr model.RangeReaderIF, size int64, ext string) (*os.File, error) {
	f, err := os.CreateTemp("", "openlist-video-thumb-*"+ext)
	if err != nil {
		return nil, fmt.Errorf("create temp video: %w", err)
	}
	fail := func(err error) (*os.File, error) {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return nil, err
	}
	const block = 1 << 20 // 1 MiB
	for offset := int64(0); offset < size; {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		length := int64(block)
		if remain := size - offset; remain < length {
			length = remain
		}
		rc, err := rr.RangeRead(ctx, http_range.Range{Start: offset, Length: length})
		if err != nil {
			return fail(fmt.Errorf("range read video at %d: %w", offset, err))
		}
		n, copyErr := io.Copy(f, rc)
		_ = rc.Close()
		if copyErr != nil {
			return fail(fmt.Errorf("copy video at %d: %w", offset, copyErr))
		}
		if n <= 0 {
			break
		}
		offset += n
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fail(fmt.Errorf("seek temp video: %w", err))
	}
	return f, nil
}

// probeVideoDuration 用 ffprobe 读取视频时长（秒）。
func probeVideoDuration(videoPath string) (float64, error) {
	out, err := ffmpeg.ProbeWithTimeout(videoPath, videoThumbProbeTimeout, ffmpeg.KwArgs{})
	if err != nil {
		return 0, err
	}
	var probe struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal([]byte(out), &probe); err != nil {
		return 0, fmt.Errorf("parse ffprobe output: %w", err)
	}
	duration, err := strconv.ParseFloat(probe.Format.Duration, 64)
	if err != nil {
		return 0, fmt.Errorf("parse duration %q: %w", probe.Format.Duration, err)
	}
	return duration, nil
}

// ffmpegWebpFromFile 从本地视频文件的指定秒数取一帧，编码为 WEBP。
func ffmpegWebpFromFile(videoPath string, ss float64) ([]byte, error) {
	inArgs := ffmpeg.KwArgs{"ss": fmt.Sprintf("%f", ss), "noaccurate_seek": ""}
	outArgs := ffmpeg.KwArgs{"vframes": 1, "format": "image2pipe", "vcodec": "libwebp", "an": ""}
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	cmd := ffmpeg.Input(videoPath, inArgs).
		Output("pipe:1", outArgs).WithOutput(stdout, stderr).Silent(true)
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffmpeg: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	if stdout.Len() == 0 {
		return nil, errors.New("ffmpeg produced empty webp")
	}
	return stdout.Bytes(), nil
}

// videoThumbVersion 返回由 webp 修改时间和大小组成的短版本号，
// 附加到签名 URL 后，webp 更新时浏览器会重新拉取。
func videoThumbVersion(obj model.Obj) string {
	if obj == nil {
		return ""
	}
	return strconv.FormatInt(obj.ModTime().UnixNano(), 36) + "-" + strconv.FormatInt(obj.GetSize(), 36)
}

// appendThumbVersion 给已签名 URL 追加版本号；签名中间件忽略该参数，签名仍然有效。
func appendThumbVersion(base, version string) string {
	if version == "" {
		return base
	}
	return base + "&v=" + version
}

// isVideoThumbnailTarget 判断对象是否需要自动生成缩略图。
func isVideoThumbnailTarget(enabled, isDir bool, name string) bool {
	return enabled && !isDir && utils.GetFileType(name) == conf.VIDEO
}
