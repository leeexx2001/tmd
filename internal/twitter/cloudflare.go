package twitter

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/go-resty/resty/v2"
	log "github.com/sirupsen/logrus"
)

// ErrCloudflareRateLimit 标记 Cloudflare 在 x.com 边缘返回的 IP 级 1015 限流。
var ErrCloudflareRateLimit = errors.New("cloudflare rate limit (1015)")

func isCloudflareRateLimitError(err error) bool {
	return errors.Is(err, ErrCloudflareRateLimit)
}

// Cloudflare 以 HTTP 429 + HTML 页面返回 Error 1015 时，是 x.com 在边缘按出口 IP
// 做的临时限流，不是 Twitter API 的账号级 429（没有 rate-limit 头，换账号和换 Cookie
// 都无效，因为所有账号共享同一个代理 IP）。对此采用全局指数退避：首次 30 秒，
// 之后 60s/120s/240s，封顶 5 分钟；任意一次 API 请求成功后重置为 30 秒。
var (
	cloudflareBackoffBase = 30 * time.Second
	cloudflareBackoffMax  = 5 * time.Minute

	cloudflareLimitMu    sync.Mutex
	cloudflareLimitUntil time.Time
	cloudflareLimitStep  int
)

// isCloudflareRateLimit 判断响应是否为 Cloudflare 1015 限流页。
func isCloudflareRateLimit(resp *resty.Response) bool {
	if resp == nil || resp.StatusCode() != 429 {
		return false
	}
	if !strings.Contains(strings.ToLower(resp.Header().Get("Content-Type")), "text/html") {
		return false
	}
	body := strings.ToLower(resp.String())
	return strings.Contains(body, "cloudflare") && strings.Contains(body, "1015")
}

// noteCloudflareRateLimit 记录一次 1015 限流并返回当前应等待的时长。
// 同一个退避窗口内的并发命中不会重复升级退避级别。
func noteCloudflareRateLimit() time.Duration {
	now := time.Now()
	cloudflareLimitMu.Lock()
	defer cloudflareLimitMu.Unlock()
	if now.Before(cloudflareLimitUntil) {
		return time.Until(cloudflareLimitUntil)
	}
	backoff := cloudflareBackoffBase
	for range cloudflareLimitStep {
		backoff *= 2
		if backoff >= cloudflareBackoffMax {
			backoff = cloudflareBackoffMax
			break
		}
	}
	cloudflareLimitStep++
	cloudflareLimitUntil = now.Add(backoff)
	log.Warnf("[twitter] Cloudflare IP rate limit (1015) on x.com: all accounts share the proxy exit IP; pausing requests (check proxy/exit IP). backoff=%s until=%s",
		backoff.Round(time.Second), cloudflareLimitUntil.Format(time.RFC3339))
	return backoff
}

func waitCloudflareCooldown(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		wait := cloudflareCooldownRemaining()
		if wait <= 0 {
			return nil
		}
		if err := sleepContext(ctx, wait); err != nil {
			return err
		}
	}
}

func cloudflareCooldownRemaining() time.Duration {
	cloudflareLimitMu.Lock()
	defer cloudflareLimitMu.Unlock()
	if cloudflareLimitUntil.IsZero() {
		return 0
	}
	rem := time.Until(cloudflareLimitUntil)
	if rem <= 0 {
		return 0
	}
	return rem
}

func cloudflareLimitDeadline() time.Time {
	cloudflareLimitMu.Lock()
	defer cloudflareLimitMu.Unlock()
	if cloudflareLimitUntil.IsZero() || !time.Now().Before(cloudflareLimitUntil) {
		return time.Time{}
	}
	return cloudflareLimitUntil
}

// resetCloudflareBackoffIfRecovered 在成功请求后重置退避级别。
// 退避窗口内返回的成功（来自窗口前发出的在途请求）不重置，避免并发竞态。
func resetCloudflareBackoffIfRecovered() {
	now := time.Now()
	cloudflareLimitMu.Lock()
	defer cloudflareLimitMu.Unlock()
	if now.Before(cloudflareLimitUntil) {
		return
	}
	cloudflareLimitUntil = time.Time{}
	cloudflareLimitStep = 0
}

func resetCloudflareLimitState() {
	cloudflareLimitMu.Lock()
	cloudflareLimitUntil = time.Time{}
	cloudflareLimitStep = 0
	cloudflareLimitMu.Unlock()
}
