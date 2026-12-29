package twitter

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-resty/resty/v2"
	log "github.com/sirupsen/logrus"
	"github.com/unkmonster/tmd/internal/logging"
	"github.com/unkmonster/tmd/internal/utils"
)

const bearer = "AAAAAAAAAAAAAAAAAAAAANRILgAAAAAAnNwIzUejRCOuH5E6I8xnZz4puTs%3D1Zv7ttfk8LF81IUq16cHjhLTvJu4FA33AGWWjCpTnA"

var clientScreenNames sync.Map
var clientErrors sync.Map
var clientRateLimiters sync.Map
var clientCooldowns sync.Map
var apiCounts sync.Map

var globalCooldownMu sync.Mutex
var globalCooldownUntil time.Time
var additionalClientCursor atomic.Uint64

var (
	defaultClientCooldown = 60 * time.Second
	rateLimitInsurance    = 5 * time.Second
	maxClientCooldown     = 15 * time.Minute
)

const defaultBrowserUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

func SetClientAuth(client *resty.Client, authToken string, ct0 string) {
	clientErrors.Delete(client)
	clientCooldowns.Delete(client)
	client.SetAuthToken(bearer)
	// Replace existing auth_token/ct0 cookies cleanly to avoid duplicates on re-auth
	filtered := make([]*http.Cookie, 0, len(client.Cookies)+2)
	for _, ck := range client.Cookies {
		if ck != nil && ck.Name != "auth_token" && ck.Name != "ct0" {
			filtered = append(filtered, ck)
		}
	}
	client.Cookies = filtered
	client.SetCookie(&http.Cookie{
		Name:   "auth_token",
		Value:  authToken,
		Domain: ".x.com",
		Path:   "/",
	})
	client.SetCookie(&http.Cookie{
		Name:   "ct0",
		Value:  ct0,
		Domain: ".x.com",
		Path:   "/",
	})
	client.SetHeaders(map[string]string{
		"User-Agent":                defaultBrowserUserAgent,
		"Accept":                    "*/*",
		"Accept-Language":           "en-US,en;q=0.9",
		"Referer":                   HOST + "/",
		"X-Twitter-Active-User":     "yes",
		"X-Twitter-Auth-Type":       "OAuth2Session",
		"X-Twitter-Client-Language": "en",
		"X-Csrf-Token":              ct0,
	})
}

func newConfiguredClient(authToken string, ct0 string) *resty.Client {
	client := resty.New()
	// 鉴权
	SetClientAuth(client, authToken, ct0)

	// 错误检查
	client.OnAfterResponse(func(c *resty.Client, r *resty.Response) error {
		if r.StatusCode() >= 400 {
			body := utils.SummarizeHTTPBody(string(r.Body()), 200)
			log.Debugf("[twitter] Response error endpoint=%s account=%s status=%d retry_after=%s body=%q",
				endpointForLog(r.Request.URL), ClientNameForLog(c), r.StatusCode(), r.Header().Get("Retry-After"), logging.RedactSensitiveText(body))
		}
		if r.StatusCode() == http.StatusTooManyRequests {
			if isCloudflareRateLimit(r) {
				noteCloudflareRateLimit()
			} else {
				setClientCooldown(c, cooldownFromResponse(r))
			}
		}
		if err := CheckApiResp(r.Body()); err != nil {
			if r.StatusCode() == http.StatusUnauthorized {
				SetClientError(c, err)
			} else if apiErr, ok := err.(*TwitterApiError); ok {
				if IsFatalAccountError(apiErr.Code) {
					SetClientError(c, apiErr)
				} else if apiErr.Code == ErrExceedPostLimit {
					setClientCooldown(c, cooldownFromResponse(r))
				}
			}
			return err
		}
		if err := utils.CheckRespStatus(r); err != nil {
			if r.StatusCode() == http.StatusUnauthorized {
				SetClientError(c, err)
			}
			if isCloudflareRateLimit(r) {
				err = fmt.Errorf("%w: %w", ErrCloudflareRateLimit, err)
			}
			return err
		}
		return nil
	})

	// 重试
	client.SetRetryCount(5)

	// 条件 1: TCP/网络错误（非 Twitter API 错误）
	client.AddRetryCondition(func(r *resty.Response, err error) bool {
		if err == ErrWouldBlock {
			return false
		}
		// 网络连接错误（连接重置、断开等）
		if err != nil {
			errStr := err.Error()
			if strings.Contains(errStr, "connection reset") ||
				strings.Contains(errStr, "broken pipe") ||
				strings.Contains(errStr, "timeout") {
				return true
			}
		}
		// 其他 TCP 错误（非 TwitterApiError 或 HttpStatusError）
		var apiErr *TwitterApiError
		var statusErr *utils.HttpStatusError
		return !errors.As(err, &apiErr) && !errors.As(err, &statusErr) && err != nil
	})

	// 条件 2: Twitter API 错误（包括服务器内部错误）
	client.AddRetryCondition(func(r *resty.Response, err error) bool {
		if r != nil && r.StatusCode() == http.StatusUnauthorized {
			return false
		}
		var v *TwitterApiError
		if !errors.As(err, &v) {
			return false
		}
		// 服务器端错误都应该重试
		switch v.Code {
		case ErrTimeout, // 29
			ErrOverCapacity, // 130
			ErrDependency,   // 0
			-1:              // Internal/Unspecified/Unknown
			return true
		}
		return false
	})

	// 条件 3: HTTP 状态码错误
	client.AddRetryCondition(func(r *resty.Response, err error) bool {
		// 检查 r 是否为 nil（请求完全失败时）
		if r == nil {
			return false
		}
		// HTTP 5xx 服务器错误
		if r.StatusCode() >= 500 && r.StatusCode() < 600 {
			return true
		}
		// HTTP 429 已在 OnAfterResponse 中触发冷却熔断，不再在同账号上快速重试，交给多账号调度切换。
		return false
	})

	client.SetTransport(&http.Transport{
		MaxIdleConns:          0,
		MaxIdleConnsPerHost:   100,             // 每个主机最大并发连接数
		IdleConnTimeout:       5 * time.Second, // 连接空闲 n 秒后断开它
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 5 * time.Second,
		Proxy:                 http.ProxyFromEnvironment,
	})
	client.SetTimeout(15 * time.Second)
	return client
}

// Login 登录 Twitter 并初始化鉴权、重试与冷却策略。
func Login(ctx context.Context, authToken string, ct0 string) (*resty.Client, string, error) {
	client := newConfiguredClient(authToken, ct0)

	screenName, err := GetSelfScreenName(ctx, client)
	if err != nil {
		return nil, "", err
	}

	clientScreenNames.Store(client, screenName)
	return client, screenName, nil
}

func GetClientScreenName(client *resty.Client) string {
	if v, ok := clientScreenNames.Load(client); ok {
		return v.(string)
	}
	return ""
}

var ErrWouldBlock = fmt.Errorf("EWOULDBLOCK")

type xRateLimit struct {
	ResetTime time.Time
	Remaining int
	Limit     int
	Ready     bool
	Url       string
	Mtx       sync.Mutex
}

func (rl *xRateLimit) _wouldBlock() bool {
	threshold := max(2*rl.Limit/100, 1)
	return rl.Remaining <= threshold && time.Now().Before(rl.ResetTime)
}

func (rl *xRateLimit) wouldBlock() bool {
	rl.Mtx.Lock()
	defer rl.Mtx.Unlock()
	return rl._wouldBlock()
}

func (rl *xRateLimit) preRequest(ctx context.Context, nonBlocking bool) error {
	rl.Mtx.Lock()
	defer rl.Mtx.Unlock()

	if ctx.Err() != nil {
		return ctx.Err()
	}

	if time.Now().After(rl.ResetTime) {
		log.Debugf("[rate-limit] Expired endpoint=%s", endpointForLog(rl.Url))
		rl.Ready = false // 后续的请求等待本次请求完成更新速率限制
		return nil
	}

	if !rl._wouldBlock() {
		rl.Remaining--
		return nil
	} else {
		if nonBlocking {
			log.Debugf("[rate-limit] Would block endpoint=%s remaining=%d limit=%d reset_at=%s", endpointForLog(rl.Url), rl.Remaining, rl.Limit, rl.ResetTime.Format(time.RFC3339))
			return ErrWouldBlock
		}

		insurance := rateLimitInsurance
		wakeAt := rl.ResetTime.Add(insurance)
		log.Warnf("[rate-limit] Sleeping endpoint=%s wake_at=%s remaining=%d limit=%d", endpointForLog(rl.Url), wakeAt.Format(time.RFC3339), rl.Remaining, rl.Limit)

		select {
		case <-time.After(time.Until(rl.ResetTime) + insurance):
			rl.Ready = false
		case <-ctx.Done():
		}
		return nil
	}
}

// 必须返回 nil 或就绪的 rateLimit，否则死锁
func makeRateLimit(resp *resty.Response) *xRateLimit {
	header := resp.Header()
	limit := header.Get("X-Rate-Limit-Limit")
	if limit == "" {
		return nil // 没有速率限制信息
	}
	remaining := header.Get("X-Rate-Limit-Remaining")
	if remaining == "" {
		return nil // 没有速率限制信息
	}
	resetTime := header.Get("X-Rate-Limit-Reset")
	if resetTime == "" {
		return nil // 没有速率限制信息
	}

	resetTimeNum, err := strconv.ParseInt(resetTime, 10, 64)
	if err != nil {
		return nil
	}
	remainingNum, err := strconv.Atoi(remaining)
	if err != nil {
		return nil
	}
	limitNum, err := strconv.Atoi(limit)
	if err != nil {
		return nil
	}

	u, _ := url.Parse(resp.Request.URL)
	urlStr := u.Host + u.Path

	resetTimeTime := time.Unix(resetTimeNum, 0)
	return &xRateLimit{
		ResetTime: resetTimeTime,
		Remaining: remainingNum,
		Limit:     limitNum,
		Ready:     true,
		Url:       urlStr,
	}
}

type rateLimiter struct {
	limits      sync.Map
	conds       sync.Map
	nonBlocking bool
}

func newRateLimiter(nonBlocking bool) rateLimiter {
	return rateLimiter{nonBlocking: nonBlocking}
}

func (rateLimiter *rateLimiter) check(ctx context.Context, url *url.URL) error {
	if !rateLimiter.shouldWork(url) {
		return nil
	}

	path := url.Path
	cod, _ := rateLimiter.conds.LoadOrStore(path, sync.NewCond(&sync.Mutex{}))
	cond := cod.(*sync.Cond)
	cond.L.Lock()
	defer cond.L.Unlock()

	lim, loaded := rateLimiter.limits.LoadOrStore(path, &xRateLimit{})
	limit, _ := lim.(*xRateLimit)
	if !loaded {
		// 首次遇见某路径时直接请求初始化它，后续请求等待这次请求使 limit 就绪
		// 响应中没有速率限制信息：此键赋空，意味不进行速率限制
		return nil
	}

	/*
		同一时刻仅允许一个未就绪的请求通过检查，其余在这里阻塞，等待前者将速率限制就绪
		未就绪的情况：
		1. 首次请求
		2. 休眠后，速率限制过期

		响应钩子中必须使此键就绪/赋空/删除键并唤醒一个新请求，否则会死锁
	*/
	for limit != nil && !limit.Ready {
		cond.Wait()
		lim, loaded := rateLimiter.limits.LoadOrStore(path, &xRateLimit{})
		if !loaded {
			// 上个请求失败了，从它身上继承初始化速率限制的重任
			return nil
		}
		limit, _ = lim.(*xRateLimit)
	}

	// limiter 为 nil 意味着不对此路径做速率限制
	if limit != nil {
		return limit.preRequest(ctx, rateLimiter.nonBlocking)
	}
	return nil
}

// 重置非就绪的速率限制，使其可检查，否则死锁
func (rateLimiter *rateLimiter) reset(url *url.URL, resp *resty.Response) {
	if !rateLimiter.shouldWork(url) {
		return
	}

	path := url.Path
	co, ok := rateLimiter.conds.Load(path)
	if !ok {
		return // BeforeRequest 从未调用的情况下调用了 OnError/OnRetry
	}
	cond := co.(*sync.Cond)
	cond.L.Lock()
	defer cond.L.Unlock()

	lim, ok := rateLimiter.limits.Load(path)
	if !ok {
		return
	}
	limit, _ := lim.(*xRateLimit)
	if limit == nil {
		return
	}
	if limit.Ready {
		if resp != nil && resp.RawResponse != nil && resp.StatusCode() == http.StatusTooManyRequests {
			if rl := makeRateLimit(resp); rl != nil {
				rl.Remaining = 0
				rateLimiter.limits.Store(path, rl)
				log.Debugf("[rate-limit] Exhausted on 429 endpoint=%s reset_at=%s", endpointForLog(rl.Url), rl.ResetTime.Format(time.RFC3339))
				cond.Broadcast()
			}
		}
		return
	}

	if resp != nil && resp.RawResponse != nil {
		// 请求成功，或发生了错误/触发了重试条件但有能力更新速率限制
		rateLimit := makeRateLimit(resp)
		if rateLimit != nil {
			rateLimiter.limits.Store(path, rateLimit)
			log.Debugf("[rate-limit] Updated endpoint=%s remaining=%d limit=%d reset_at=%s", endpointForLog(rateLimit.Url), rateLimit.Remaining, rateLimit.Limit, rateLimit.ResetTime.Format(time.RFC3339))
		} else if resp.StatusCode() >= 400 {
			// 错误响应缺少速率限制头时不永久禁用限流，回退到未初始化状态
			rateLimiter.limits.Delete(path)
			log.Debugf("[rate-limit] Reset endpoint=%s reason=error_without_headers status=%d", endpointForLog(path), resp.StatusCode())
		} else {
			rateLimiter.limits.Store(path, (*xRateLimit)(nil))
			log.Debugf("[rate-limit] Disabled endpoint=%s reason=no_headers", endpointForLog(path))
		}
		cond.Broadcast()
	} else {
		// 将此路径设为首次请求前的状态
		rateLimiter.limits.Delete(path)
		log.Debugf("[rate-limit] Reset endpoint=%s reason=no_response", endpointForLog(path))
		cond.Signal()
	}
}

func (*rateLimiter) shouldWork(url *url.URL) bool {
	return !strings.HasSuffix(url.Host, "twimg.com")
}

func (rl *rateLimiter) wouldBlock(path string) bool {
	if v, ok := rl.limits.Load(path); ok {
		if limit, ok := v.(*xRateLimit); ok {
			return limit != nil && limit.wouldBlock()
		}
	}
	return false
}

func (rl *rateLimiter) waitDuration(path string) time.Duration {
	if rl == nil {
		return 0
	}
	v, ok := rl.limits.Load(path)
	if !ok {
		return 0
	}
	limit, ok := v.(*xRateLimit)
	if !ok || limit == nil {
		return 0
	}
	limit.Mtx.Lock()
	defer limit.Mtx.Unlock()
	if !limit._wouldBlock() {
		return 0
	}
	wait := time.Until(limit.ResetTime) + rateLimitInsurance
	if wait < 10*time.Millisecond {
		wait = 10 * time.Millisecond
	}
	return wait
}

func rateLimitWaitDuration(cli *resty.Client, path string) time.Duration {
	if cli == nil || path == "" {
		return 0
	}
	rl := GetClientRateLimiter(cli)
	if rl == nil {
		return 0
	}
	return rl.waitDuration(path)
}

func waitClientReady(ctx context.Context, cli *resty.Client, path string) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := GetClientError(cli); err != nil {
			return err
		}
		wait := clientCooldownRemaining(cli)
		if rlWait := rateLimitWaitDuration(cli, path); rlWait > wait {
			wait = rlWait
		}
		if cfWait := cloudflareCooldownRemaining(); cfWait > wait {
			wait = cfWait
		}
		if wait <= 0 {
			return nil
		}
		log.Debugf("[rate-limit] Waiting client ready endpoint=%s account=%s dur=%s", endpointForLog(path), ClientNameForLog(cli), wait.Round(time.Millisecond))
		if err := sleepContext(ctx, wait); err != nil {
			return err
		}
	}
}

func EnableRateLimit(client *resty.Client) {
	rateLimiter := newRateLimiter(true)
	clientRateLimiters.Store(client, &rateLimiter)

	client.OnBeforeRequest(func(c *resty.Client, req *resty.Request) error {
		u, err := url.Parse(req.URL)
		if err != nil {
			return err
		}
		return rateLimiter.check(req.Context(), u)
	})

	client.OnSuccess(func(c *resty.Client, resp *resty.Response) {
		rateLimiter.reset(resp.Request.RawRequest.URL, resp)
	})

	client.OnError(func(req *resty.Request, err error) {
		// onbeforerequest 返回假会导致 rawRequest 为空
		if req == nil || req.RawRequest == nil {
			return
		}

		var resp *resty.Response
		if v, ok := err.(*resty.ResponseError); ok {
			// Do something with v.Response
			resp = v.Response
		}
		// Log the error, increment a metric, etc...
		rateLimiter.reset(req.RawRequest.URL, resp)
	})

	client.AddRetryHook(func(resp *resty.Response, err error) {
		// 请求发起前的错误
		if resp == nil || resp.Request == nil || resp.Request.RawRequest == nil {
			return
		}
		rateLimiter.reset(resp.Request.RawRequest.URL, resp)
	})
}

func EnableRequestCounting(client *resty.Client) {
	client.OnBeforeRequest(func(c *resty.Client, req *resty.Request) error {
		url, err := url.Parse(req.URL)
		if err != nil {
			return err
		}

		if strings.HasSuffix(url.Host, "twimg.com") {
			return nil
		}

		v, _ := apiCounts.LoadOrStore(url.Path, &atomic.Int32{})
		if counter, ok := v.(*atomic.Int32); ok {
			counter.Add(1)
		}
		return nil
	})
}

func ReportRequestCount() {
	apiCounts.Range(func(key, value any) bool {
		if counter, ok := value.(*atomic.Int32); ok {
			log.Debugf("[rate-limit] Request count endpoint=%s count=%d", endpointForLog(fmt.Sprint(key)), counter.Load())
		}
		return true
	})
}

// x.com/home 将内嵌 JSON 序列化在脚本字符串里，键与值引号带反斜杠转义。
var screenNamePattern = regexp.MustCompile(`\\?"screen_name\\?":\\?"([^"\\]+)\\?"`)

func extractScreenNameFromHome(home []byte) string {
	subs := screenNamePattern.FindStringSubmatch(string(home))
	if len(subs) == 0 {
		return ""
	}
	return subs[1]
}

func GetSelfScreenName(ctx context.Context, client *resty.Client) (string, error) {
	// 首页是 HTML 导航请求：使用独立客户端仅携带 Cookie 与浏览器 UA，
	// 避免继承 Bearer token、API/CORS 头以及 OnAfterResponse 全局状态钩子。
	homeClient := resty.New()
	homeClient.SetCookies(client.Cookies)
	if client.GetClient() != nil && client.GetClient().Transport != nil {
		homeClient.SetTransport(client.GetClient().Transport)
	}
	homeClient.SetTimeout(15 * time.Second)
	homeClient.SetRetryCount(3)
	homeClient.AddRetryCondition(func(r *resty.Response, err error) bool {
		if err != nil {
			return true
		}
		return r != nil && r.StatusCode() >= 500 && r.StatusCode() < 600
	})

	req := homeClient.R().SetContext(ctx).SetHeaders(map[string]string{
		"User-Agent": defaultBrowserUserAgent,
		"Accept":     "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
	})
	resp, err := req.Get("https://x.com/home")

	if err != nil {
		return "", err
	}
	if err := utils.CheckRespStatus(resp); err != nil {
		return "", err
	}
	sname := extractScreenNameFromHome(resp.Body())
	if sname == "" {
		return "", fmt.Errorf("failed to extract screen_name from x.com/home (cookie may be expired or invalid)")
	}
	return sname, nil
}

func GetClientError(cli *resty.Client) error {
	if v, ok := clientErrors.Load(cli); ok {
		return v.(error)
	}
	return nil
}

func SetClientError(cli *resty.Client, err error) {
	clientErrors.Store(cli, err)
	if err != nil {
		log.Warnf("[twitter] Account unavailable account=%s error=%q", ClientNameForLog(cli), logging.RedactError(err))
	}
}

func parseRetryAfter(header string) time.Duration {
	if secs, err := strconv.Atoi(strings.TrimSpace(header)); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return defaultClientCooldown
}

func cooldownFromResponse(r *resty.Response) time.Duration {
	if r == nil {
		return defaultClientCooldown
	}
	rawRetryAfter := strings.TrimSpace(r.Header().Get("Retry-After"))
	if rawRetryAfter != "" {
		if secs, err := strconv.Atoi(rawRetryAfter); err == nil && secs > 0 {
			d := time.Duration(secs) * time.Second
			if d > maxClientCooldown {
				return maxClientCooldown
			}
			return d
		}
		if t, err := http.ParseTime(rawRetryAfter); err == nil {
			if d := time.Until(t); d > 0 {
				if d > maxClientCooldown {
					return maxClientCooldown
				}
				return d
			}
		}
	}
	if rawReset := strings.TrimSpace(r.Header().Get("X-Rate-Limit-Reset")); rawReset != "" {
		if resetUnix, err := strconv.ParseInt(rawReset, 10, 64); err == nil && resetUnix > 0 {
			if d := time.Until(time.Unix(resetUnix, 0)) + rateLimitInsurance; d > 0 {
				if d > maxClientCooldown {
					return maxClientCooldown
				}
				return d
			}
		}
	}
	return defaultClientCooldown
}

func clientCooldownRemaining(cli *resty.Client) time.Duration {
	if cli == nil {
		return 0
	}
	v, ok := clientCooldowns.Load(cli)
	if !ok {
		return 0
	}
	until := v.(time.Time)
	rem := time.Until(until)
	if rem > 0 {
		return rem
	}
	clientCooldowns.Delete(cli)
	return 0
}

func setClientCooldown(cli *resty.Client, d time.Duration) {
	if cli == nil || d <= 0 {
		return
	}
	until := time.Now().Add(d)
	setClientCooldownUntil(cli, until)
	log.Warnf("[twitter] Account cooldown account=%s until=%s dur=%s", ClientNameForLog(cli), until.Format(time.RFC3339), d.Round(time.Second))
}

func setClientCooldownUntil(cli *resty.Client, until time.Time) {
	if cli == nil {
		return
	}
	if until.IsZero() {
		clientCooldowns.Delete(cli)
		return
	}
	clientCooldowns.Store(cli, until)
}

func clientInCooldown(cli *resty.Client) bool {
	return clientCooldownRemaining(cli) > 0
}

func allAdditionalInCooldown(additional []*resty.Client) bool {
	if len(additional) == 0 {
		return false
	}
	for _, cli := range additional {
		if cli == nil {
			continue
		}
		if !clientInCooldown(cli) {
			return false
		}
	}
	return true
}

func armGlobalCooldownIfIdle(d time.Duration) {
	if d <= 0 {
		return
	}
	now := time.Now()
	globalCooldownMu.Lock()
	if globalCooldownUntil.After(now) {
		globalCooldownMu.Unlock()
		return
	}
	until := now.Add(d)
	globalCooldownUntil = until
	globalCooldownMu.Unlock()
	log.Warnf("[twitter] Global cooldown until=%s dur=%s", until.Format(time.RFC3339), d.Round(time.Second))
}

func waitGlobalCooldown(ctx context.Context) error {
	for {
		globalCooldownMu.Lock()
		until := globalCooldownUntil
		globalCooldownMu.Unlock()
		if cfUntil := cloudflareLimitDeadline(); cfUntil.After(until) {
			until = cfUntil
		}
		if until.IsZero() || !time.Now().Before(until) {
			return nil
		}
		log.Debugf("[rate-limit] Global cooldown wait until=%s", until.Format(time.RFC3339))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Until(until)):
		}
	}
}

func GetClientRateLimiter(cli *resty.Client) *rateLimiter {
	if v, ok := clientRateLimiters.Load(cli); ok {
		return v.(*rateLimiter)
	}
	return nil
}

// SelectClientMFQ 带指数退避的 MFQ 客户端选择
// Q1: 只用附加账户（非受保护用户优先）
// Q2: 附加账户 + 主账户 + 指数退避
// Q3: 受保护用户 → 主账户独占（仅在已知用户信息时生效）
func SelectClientMFQ(ctx context.Context, master *resty.Client, additional []*resty.Client, user *User, path string) *resty.Client {
	if err := waitGlobalCooldown(ctx); err != nil {
		return nil
	}
	// 只有全部附加账号都进入冷却/触发过限流时，才设置全局冷却；只在空闲时设置一次，避免被并发等待者反复顺延。
	if allAdditionalInCooldown(additional) {
		armGlobalCooldownIfIdle(defaultClientCooldown)
	}
	// Q3: 受保护用户 → 主账户独占（仅在已知用户信息时生效）
	if user != nil && user.IsProtected {
		if master == nil || GetClientError(master) != nil {
			log.Warnf("[rate-limit] Master client unavailable for protected user endpoint=%s user=@%s", endpointForLog(path), user.ScreenName)
			return nil
		}
		if err := waitClientReady(ctx, master, path); err != nil {
			return nil
		}
		log.Debugf("[rate-limit] Selected protected-user client endpoint=%s account=%s user=@%s", endpointForLog(path), ClientNameForLog(master), user.ScreenName)
		return master
	}

	// Q1: 顺序轮询附加账号，避免每次都把压力集中到第一个账号。
	if len(additional) > 0 {
		start := int(additionalClientCursor.Add(1)-1) % len(additional)
		for i := 0; i < len(additional); i++ {
			cli := additional[(start+i)%len(additional)]
			if cli == nil || GetClientError(cli) != nil {
				continue
			}
			if clientInCooldown(cli) {
				log.Debugf("[rate-limit] Skipping cooling additional client endpoint=%s account=%s", endpointForLog(path), ClientNameForLog(cli))
				continue
			}
			rl := GetClientRateLimiter(cli)
			if rl == nil || !rl.wouldBlock(path) {
				log.Debugf("[rate-limit] Selected additional client endpoint=%s account=%s", endpointForLog(path), ClientNameForLog(cli))
				return cli
			}
		}
	}

	// Q2: 附加账户 + 主账户 + 指数退避
	backoff := 3 * time.Second
	maxBackoff := 60 * time.Second
	clients := make([]*resty.Client, 0, len(additional)+1)
	for _, cli := range additional {
		if cli != nil {
			clients = append(clients, cli)
		}
	}
	if master != nil {
		clients = append(clients, master)
	}
	if len(clients) == 0 {
		return nil
	}

	for ctx.Err() == nil {
		// 一轮：检查所有账户
		rateLimited := 0
		errs := 0
		var earliestReady time.Duration
		recordWait := func(d time.Duration) {
			if d <= 0 {
				return
			}
			if earliestReady == 0 || d < earliestReady {
				earliestReady = d
			}
		}
		for _, cli := range clients {
			if GetClientError(cli) != nil {
				errs++
				continue
			}
			if rem := clientCooldownRemaining(cli); rem > 0 {
				log.Debugf("[rate-limit] Skipping cooling fallback client endpoint=%s account=%s", endpointForLog(path), ClientNameForLog(cli))
				recordWait(rem)
				rateLimited++ // 冷却中的客户端视为临时限速，等待冷却结束
				continue
			}
			rl := GetClientRateLimiter(cli)
			if rl == nil || !rl.wouldBlock(path) {
				log.Debugf("[rate-limit] Selected fallback client endpoint=%s account=%s backoff=%s", endpointForLog(path), ClientNameForLog(cli), backoff)
				return cli
			}
			recordWait(rl.waitDuration(path))
			rateLimited++ // 有客户端只是被限速，不是错误
		}

		// 所有客户端都有错误，返回 nil
		if errs == len(clients) {
			log.Warnf("[rate-limit] No available clients endpoint=%s total=%d errors=%d", endpointForLog(path), len(clients), errs)
			return nil
		}

		wait := backoff
		if earliestReady > 0 && earliestReady < wait {
			wait = earliestReady
			if wait < 10*time.Millisecond {
				wait = 10 * time.Millisecond
			}
		}

		// 有客户端只是被限速，等待后重试
		// 本轮全部失败，指数退避等待
		log.Debugf(
			"[rate-limit] All clients blocked endpoint=%s rate_limited=%d errors=%d total=%d wait=%s",
			endpointForLog(path),
			rateLimited,
			errs,
			len(clients),
			wait,
		)
		if err := sleepContext(ctx, wait); err != nil {
			return nil
		}
		backoff = min(backoff*2, maxBackoff)
	}

	return nil
}
