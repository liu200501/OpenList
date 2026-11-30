package http

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/net"
	"github.com/OpenListTeam/OpenList/v4/internal/offline_download/tool"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	log "github.com/sirupsen/logrus"
)

type SimpleHttp struct {
}

func (s SimpleHttp) Name() string {
	return "SimpleHttp"
}

func (s SimpleHttp) Items() []model.SettingItem {
	return []model.SettingItem{
		{Key: conf.SimpleHttpMaxRetry, Value: "3", Type: conf.TypeNumber, Group: model.OFFLINE_DOWNLOAD},
		{Key: conf.SimpleHttpRetryInterval, Value: "500", Type: conf.TypeNumber, Group: model.OFFLINE_DOWNLOAD},
	}
}

func (s SimpleHttp) Init() (string, error) {
	return "ok", nil
}

func (s SimpleHttp) IsReady() bool {
	return true
}

func (s SimpleHttp) AddURL(args *tool.AddUrlArgs) (string, error) {
	panic("should not be called")
}

func (s SimpleHttp) Remove(task *tool.DownloadTask) error {
	panic("should not be called")
}

func (s SimpleHttp) Status(task *tool.DownloadTask) (*tool.Status, error) {
	panic("should not be called")
}

func (s SimpleHttp) Run(task *tool.DownloadTask) error {
	streamPut := task.DeletePolicy == tool.UploadDownloadStream
	method := http.MethodGet
	if streamPut {
		method = http.MethodHead
	}
	resp, err := doWithRetry(task, method, streamPut)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	filename, err := resolveFilename(resp)
	if err != nil {
		return err
	}
	fileSize := resp.ContentLength
	if fileSize < 0 {
		fileSize, err = sizeFromContentRange(resp.Header)
		if err != nil {
			return err
		}
	}
	task.SetTotalBytes(fileSize)
	if streamPut {
		task.TempDir = filename
		return nil
	}
	// save to temp dir
	if err := os.MkdirAll(task.TempDir, os.ModePerm); err != nil {
		return err
	}
	filePath := filepath.Join(task.TempDir, filename)
	cleanTempDir := filepath.Clean(task.TempDir) + string(filepath.Separator)
	if !strings.HasPrefix(filepath.Clean(filePath)+string(filepath.Separator), cleanTempDir) {
		return fmt.Errorf("filename illegal")
	}
	file, err := os.Create(filePath)
	if err != nil {
		return err
	}
	defer file.Close()
	err = utils.CopyWithCtx(task.Ctx(), file, resp.Body, fileSize, task.SetProgress)
	return err
}

func newRequest(task *tool.DownloadTask, method string, streamPut bool) (*http.Request, error) {
	req, err := http.NewRequestWithContext(task.Ctx(), method, task.Url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", base.UserAgent)
	if streamPut {
		req.Header.Set("Range", "bytes=0-")
	}
	return req, nil
}

// doWithRetry 处理认证与响应头阶段的重试。此时还没有任何字节落地，
// 重试的代价仅是一次握手，因此这里可以放心重发。
func doWithRetry(task *tool.DownloadTask, method string, streamPut bool) (*http.Response, error) {
	retries := maxRetry()
	interval := retryInterval()
	for attempt := 0; ; attempt++ {
		req, err := newRequest(task, method, streamPut)
		if err != nil {
			return nil, err
		}
		resp, err := net.HttpClient().Do(req)
		if err == nil && resp.StatusCode < 400 {
			return resp, nil
		}
		if err == nil {
			code := resp.StatusCode
			resp.Body.Close()
			if !isRetryableStatus(code) {
				return nil, fmt.Errorf("http status code %d", code)
			}
			err = fmt.Errorf("http status code %d", code)
		}
		if attempt >= retries || !isRetryableNetErr(err) {
			if attempt > 0 {
				log.Warnf("simplehttp: giving up %s after %d retries: %v", task.Url, attempt, err)
			}
			return nil, err
		}
		log.Warnf("simplehttp: %s failed (attempt %d/%d), retrying: %v", task.Url, attempt+1, retries, err)
		if err := sleepBackoff(task.Ctx(), interval, attempt); err != nil {
			return nil, err
		}
	}
}

func resolveFilename(resp *http.Response) (string, error) {
	filename, err := parseFilenameFromContentDisposition(resp.Header.Get("Content-Disposition"))
	if err != nil {
		filename, err = sanitizeFilename(resp.Request.URL.Path)
	}
	if err != nil {
		host := "unnamed"
		if resp.Request != nil && resp.Request.URL != nil {
			host = strings.ReplaceAll(resp.Request.URL.Host, ":", "_")
		}
		filename = fmt.Sprintf("%s-%d-%x", host, time.Now().UnixMilli(), rand.Uint32())
	}
	return filename, nil
}

// sizeFromContentRange 在服务端用 Content-Range 而非 Content-Length 表达大小时兜底。
func sizeFromContentRange(header http.Header) (int64, error) {
	raw := header.Get("Content-Range")
	if raw == "" {
		return 0, fmt.Errorf("remote server did not report content length")
	}
	start, end, err := http_range.ParseContentRange(raw)
	if err != nil {
		return 0, fmt.Errorf("failed to parse Content-Range [%s]: %w", raw, err)
	}
	if start < 0 || end < start {
		return 0, fmt.Errorf("invalid Content-Range [%s]", raw)
	}
	return end + 1, nil
}

func init() {
	tool.Tools.Add(&SimpleHttp{})
}