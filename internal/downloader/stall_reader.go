package downloader

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"
)

// errDownloadStalled 表示流式下载在 stallTimeout 内没有收到任何数据。
// 与调用方取消（context.Canceled）区分：它属于可重试的传输失败。
var errDownloadStalled = errors.New("download stalled: no data received")

// stallTimeoutReader 把「总时长上限」换成「连续无数据上限」。
// 每读到字节就重置计时器；超时后取消请求上下文，让阻塞中的 Read 返回错误。
// 大文件在慢速链路上可以一直下（900MB 在 2MB/s 下需要 8 分钟），
// 只有真正停滞的连接才会被中断。
type stallTimeoutReader struct {
	reader  io.Reader
	timeout time.Duration
	cancel  context.CancelFunc
	timer   *time.Timer
	fired   atomic.Bool
}

func newStallTimeoutReader(reader io.Reader, timeout time.Duration, cancel context.CancelFunc) *stallTimeoutReader {
	r := &stallTimeoutReader{reader: reader, timeout: timeout, cancel: cancel}
	r.timer = time.AfterFunc(timeout, func() {
		r.fired.Store(true)
		cancel()
	})
	return r
}

func (r *stallTimeoutReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 {
		r.timer.Reset(r.timeout)
	}
	// 内层错误用 %v 而非 %w：调用方不应把看门狗触发的取消误判为用户取消。
	if err != nil && !errors.Is(err, io.EOF) && r.fired.Load() {
		return n, fmt.Errorf("%w after %s: %v", errDownloadStalled, r.timeout, err)
	}
	return n, err
}

func (r *stallTimeoutReader) stop() {
	r.timer.Stop()
}
