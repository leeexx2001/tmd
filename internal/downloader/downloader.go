package downloader

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/go-resty/resty/v2"
	log "github.com/sirupsen/logrus"
	"github.com/unkmonster/tmd/internal/logging"
	"github.com/unkmonster/tmd/internal/utils"
)

const streamThreshold = 10 * 1024 * 1024 // 10MB
const maxDownloadRetries = 2             // 最大重试次数
const retryDelay = 2 * time.Second       // 重试间隔

// defaultStallTimeout 是连续收不到任何字节的上限。它约束的是停滞，而不是总时长：
// 慢速链路下大文件可以一直下完，卡死的连接在 60 秒后被中断并进入重试。
const defaultStallTimeout = 60 * time.Second

func waitRetryDelay(ctx context.Context, delay time.Duration) error {
	if ctx == nil {
		time.Sleep(delay)
		return nil
	}

	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// DefaultDownloader 默认下载器实现，使用独立的 HTTP 客户端下载媒体文件，
// 不携带 Twitter API 鉴权凭据，以避免敏感信息泄漏到 CDN 服务器。
type DefaultDownloader struct {
	fileWriter     FileWriter
	logger         log.FieldLogger
	downloadClient *resty.Client // 专用于媒体文件下载的客户端，无 API 鉴权
	stallTimeout   time.Duration // 连续无数据的判定上限，测试可覆盖
}

func (d *DefaultDownloader) stallTimeoutOr() time.Duration {
	if d.stallTimeout > 0 {
		return d.stallTimeout
	}
	return defaultStallTimeout
}

func newHTTPStatusError(statusCode int, url string) error {
	return &utils.HttpStatusError{
		Code: statusCode,
		Msg:  url,
	}
}

// IsNonRetriableStatusError 判断错误是否为不可重试的 HTTP 状态码（403/404）。
// 403（禁止访问）与 404（资源不存在）重试不会改变结果，调用方应直接跳过
// 而非进入重试链路。供 downloader 与 downloading 包共用，避免双实现分叉。
func IsNonRetriableStatusError(err error) bool {
	return utils.IsStatusCode(err, 403) || utils.IsStatusCode(err, 404)
}

type logField struct {
	key   string
	value interface{}
}

func orderedLogFields(req DownloadRequest, fields ...logField) string {
	parts := make([]string, 0, len(req.LogFields)+len(fields))
	used := make(map[string]struct{}, len(req.LogFields))

	for _, key := range []string{"tweet_id"} {
		if value, ok := req.LogFields[key]; ok {
			parts = append(parts, formatLogField(key, value))
			used[key] = struct{}{}
		}
	}

	keys := make([]string, 0, len(req.LogFields))
	for key := range req.LogFields {
		if _, ok := used[key]; !ok {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		parts = append(parts, formatLogField(key, req.LogFields[key]))
	}

	for _, field := range fields {
		parts = append(parts, formatLogField(field.key, field.value))
	}

	if len(parts) == 0 {
		return ""
	}
	return " " + strings.Join(parts, " ")
}

func formatLogField(key string, value interface{}) string {
	switch v := value.(type) {
	case string:
		return fmt.Sprintf("%s=%q", key, v)
	case error:
		return fmt.Sprintf("%s=%q", key, logging.RedactError(v))
	default:
		return fmt.Sprintf("%s=%v", key, v)
	}
}

// NewDownloader 创建下载器
func NewDownloader(fileWriter FileWriter) *DefaultDownloader {
	return &DefaultDownloader{
		fileWriter:     fileWriter,
		logger:         log.StandardLogger(),
		downloadClient: newDownloadClient(),
	}
}

// newDownloadClient 创建专用于媒体文件下载的 HTTP 客户端。
// 与 Twitter API 客户端不同，该客户端：
//   - 不携带任何鉴权凭据（无 Authorization、Cookie、X-Csrf-Token）
//   - 使用对大文件下载友好的超时配置
//   - 无重试逻辑（由 downloadStream 自行控制）
//   - 无 Twitter API 错误检查钩子
//
// 不设置 http.Client.Timeout：它限制的是「连接 + 读完整响应体」的总时长，
// 会按带宽把大视频截断（1 GB 在 2 MB/s 下需要 8 分钟）。整体时长由调用方
// context 决定，传输停滞由 stallTimeoutReader 兜底，TCP 建连、TLS 握手与响应头另有单项超时。
func newDownloadClient() *resty.Client {
	c := resty.New()
	c.SetTransport(&http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConnsPerHost:   100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		Proxy:                 http.ProxyFromEnvironment,
	})
	return c
}

// Download 下载单个文件
func (d *DefaultDownloader) Download(req DownloadRequest) (*DownloadResult, error) {
	// 1. 获取文件大小（HEAD 请求）
	contentLength, err := d.getContentLength(req)
	if err != nil {
		// HEAD 失败，回退到 Buffer 模式
		d.logger.Debugf("[downloader] HEAD request failed, fallback to buffer mode%s",
			orderedLogFields(req,
				logField{"url", logging.SanitizeURL(req.URL)},
				logField{"error", logging.RedactError(err)},
			))
		return d.downloadBuffer(req)
	}

	// 2. 根据大小选择策略
	if contentLength > streamThreshold {
		// 大文件：流式下载（带重试）
		d.logger.Debugf("[downloader] Using stream mode for large file%s",
			orderedLogFields(req,
				logField{"size", contentLength},
				logField{"url", logging.SanitizeURL(req.URL)},
			))
		return d.downloadStream(req, contentLength)
	} else {
		// 小文件：Buffer 下载（支持 SkipUnchanged）
		d.logger.Debugf("[downloader] Using buffer mode for small file%s",
			orderedLogFields(req,
				logField{"size", contentLength},
				logField{"url", logging.SanitizeURL(req.URL)},
			))
		return d.downloadBuffer(req)
	}
}

// getContentLength 通过 HEAD 请求获取文件大小
func (d *DefaultDownloader) getContentLength(req DownloadRequest) (int64, error) {
	headReq := d.downloadClient.R().
		SetContext(req.Context).
		SetDoNotParseResponse(true)

	for k, v := range req.Options.QueryParams {
		headReq = headReq.SetQueryParam(k, v)
	}

	resp, err := headReq.Head(req.URL)
	if err != nil {
		return 0, err
	}

	// 先检查响应是否存在
	if resp.RawResponse == nil {
		return 0, fmt.Errorf("no response")
	}

	// 确保关闭响应体
	if resp.RawResponse.Body != nil {
		resp.RawResponse.Body.Close()
	}

	contentLength := resp.RawResponse.ContentLength
	if contentLength <= 0 {
		return 0, fmt.Errorf("unknown content length")
	}

	return contentLength, nil
}

// downloadBuffer 原有 Buffer 模式（小文件）
func (d *DefaultDownloader) downloadBuffer(req DownloadRequest) (*DownloadResult, error) {
	result := &DownloadResult{}

	ctx := req.Context
	if ctx == nil {
		ctx = context.Background()
	}
	// 客户端没有总时长上限，缓冲模式同样靠停滞看门狗兜底。
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	r := d.downloadClient.R().
		SetContext(ctx).
		SetDoNotParseResponse(true)
	for k, v := range req.Options.QueryParams {
		r = r.SetQueryParam(k, v)
	}

	resp, err := r.Get(req.URL)
	if err != nil {
		result.Error = err
		return result, err
	}
	if resp.RawResponse == nil || resp.RawResponse.Body == nil {
		result.Error = fmt.Errorf("no response body")
		return result, result.Error
	}
	defer resp.RawResponse.Body.Close()

	if resp.StatusCode() < 200 || resp.StatusCode() >= 300 {
		err := newHTTPStatusError(resp.StatusCode(), req.URL)
		result.Error = err
		d.logger.Warnf("[downloader] Download failed with non-2xx status%s",
			orderedLogFields(req,
				logField{"status_code", resp.StatusCode()},
				logField{"url", logging.SanitizeURL(req.URL)},
			))
		return result, err
	}

	body := newStallTimeoutReader(resp.RawResponse.Body, d.stallTimeoutOr(), cancel)
	defer body.stop()

	data, err := io.ReadAll(body)
	if err != nil {
		result.Error = err
		return result, err
	}

	writeReq := WriteRequest{
		Path: req.Destination,
		Data: data,
		Options: WriteOptions{
			CreateVersion: req.Options.CreateVersion,
			SkipUnchanged: req.Options.SkipUnchanged,
			ModTime:       req.Options.SetModTime,
		},
	}
	writeResult, err := d.fileWriter.Write(writeReq)
	if err != nil {
		result.Error = err
		result.Success = false
		return result, err
	}

	result.Success = writeResult.Success
	result.FilePath = req.Destination
	result.FileSize = writeResult.NewSize
	result.OldSize = writeResult.OldSize
	result.Versioned = writeResult.Versioned

	return result, nil
}

// downloadStream 带重试的流式下载（大文件）
func (d *DefaultDownloader) downloadStream(req DownloadRequest, contentLength int64) (*DownloadResult, error) {
	for attempt := 1; attempt <= maxDownloadRetries; attempt++ {
		result, err := d.doDownloadStream(req, contentLength)
		if err == nil {
			// 下载成功
			if attempt > 1 {
				d.logger.Infof("[downloader] Download succeeded after retry%s",
					orderedLogFields(req,
						logField{"attempt", attempt},
						logField{"url", logging.SanitizeURL(req.URL)},
					))
			}
			return result, nil
		}

		if IsNonRetriableStatusError(err) {
			return result, err
		}

		// 调用方取消由 waitRetryDelay 提前返回，不必在此重复判断。
		if result != nil && result.Error != nil {
			// 最后一次尝试仍失败：直接返回错误。Buffer 模式不校验大小，
			// 用它兜底只会把截断的文件当成成功写盘。
			if attempt == maxDownloadRetries {
				d.logger.Warnf("[downloader] Stream download failed after max retries%s",
					orderedLogFields(req,
						logField{"attempts", maxDownloadRetries},
						logField{"url", logging.SanitizeURL(req.URL)},
						logField{"last_error", logging.RedactError(err)},
					))
				return result, err
			}

			// 记录重试日志
			d.logger.Warnf("[downloader] Download failed, retrying...%s",
				orderedLogFields(req,
					logField{"attempt", attempt},
					logField{"max_retries", maxDownloadRetries},
					logField{"url", logging.SanitizeURL(req.URL)},
					logField{"error", logging.RedactError(err)},
				))

			// 等待一段时间后重试
			if err := waitRetryDelay(req.Context, retryDelay*time.Duration(attempt)); err != nil {
				result.Error = err
				return result, err
			}
		} else {
			// 其他错误（如网络错误），直接返回，等会会记录到error.json
			return result, err
		}
	}

	return nil, fmt.Errorf("stream download retries exhausted")
}

// doDownloadStream 执行单次流式下载
func (d *DefaultDownloader) doDownloadStream(req DownloadRequest, contentLength int64) (*DownloadResult, error) {
	result := &DownloadResult{}

	ctx := req.Context
	if ctx == nil {
		ctx = context.Background()
	}
	// 独立子 context：停滞看门狗通过 cancel 打断阻塞中的 Read。
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	r := d.downloadClient.R().
		SetContext(ctx).
		SetDoNotParseResponse(true) // 关键：不自动解析响应体

	for k, v := range req.Options.QueryParams {
		r = r.SetQueryParam(k, v)
	}

	resp, err := r.Get(req.URL)
	if err != nil {
		result.Error = err
		return result, err
	}

	// 检查 RawBody 是否为 nil
	if resp.RawResponse == nil || resp.RawResponse.Body == nil {
		result.Error = fmt.Errorf("no response body")
		return result, result.Error
	}
	defer resp.RawResponse.Body.Close()

	if resp.StatusCode() < 200 || resp.StatusCode() >= 300 {
		err := newHTTPStatusError(resp.StatusCode(), req.URL)
		result.Error = err
		d.logger.Warnf("[downloader] Stream download failed with non-2xx status%s",
			orderedLogFields(req,
				logField{"status_code", resp.StatusCode()},
				logField{"url", logging.SanitizeURL(req.URL)},
			))
		return result, err
	}

	body := newStallTimeoutReader(resp.RawResponse.Body, d.stallTimeoutOr(), cancel)
	defer body.stop()

	writeReq := WriteRequest{
		Path:   req.Destination,
		Reader: body,
		Size:   contentLength,
		Options: WriteOptions{
			CreateVersion: req.Options.CreateVersion,
			SkipUnchanged: req.Options.SkipUnchanged,
			ModTime:       req.Options.SetModTime,
		},
	}
	writeResult, err := d.fileWriter.Write(writeReq)
	if err != nil {
		result.Error = err
		result.Success = false
		return result, err
	}

	// 验证文件大小是否与预期一致
	if writeResult.NewSize != contentLength {
		err := fmt.Errorf("file size mismatch: expected %d bytes, got %d bytes", contentLength, writeResult.NewSize)
		result.Error = err
		result.Success = false
		d.logger.Warnf("[downloader] Download file size mismatch%s",
			orderedLogFields(req,
				logField{"expected_size", contentLength},
				logField{"actual_size", writeResult.NewSize},
				logField{"url", logging.SanitizeURL(req.URL)},
			))

		// 删除不完整的文件
		if removeErr := os.Remove(req.Destination); removeErr != nil {
			d.logger.Warnf("[downloader] Incomplete file remove failed%s",
				orderedLogFields(req,
					logField{"url", logging.SanitizeURL(req.URL)},
					logField{"error", logging.RedactError(removeErr)},
				))
		}

		return result, err
	}

	result.Success = writeResult.Success
	result.FilePath = req.Destination
	result.FileSize = writeResult.NewSize
	result.OldSize = writeResult.OldSize
	result.Versioned = writeResult.Versioned

	return result, nil
}
