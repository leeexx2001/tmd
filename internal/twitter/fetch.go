package twitter

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/go-resty/resty/v2"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/unkmonster/tmd/internal/logging"
	"github.com/unkmonster/tmd/internal/utils"
)

var (
	fetchRetryBaseBackoff     = 2 * time.Second
	fetchRetryMaxBackoff      = 60 * time.Second
	fetchMaxTransientAttempts = 10
)

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	if ctx == nil {
		time.Sleep(d)
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func endpointPathFromURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Path
}

func validateGraphQLResponse(cli *resty.Client, resp *resty.Response) error {
	if resp == nil {
		return ErrInvalidAPIResponse
	}
	if err := CheckApiResp(resp.Body()); err != nil {
		if resp.StatusCode() == http.StatusUnauthorized {
			if GetClientError(cli) == nil {
				SetClientError(cli, err)
			}
		} else if apiErr, ok := err.(*TwitterApiError); ok {
			if IsFatalAccountError(apiErr.Code) {
				if GetClientError(cli) == nil {
					SetClientError(cli, apiErr)
				}
			} else if apiErr.Code == ErrExceedPostLimit {
				if !clientInCooldown(cli) {
					setClientCooldown(cli, cooldownFromResponse(resp))
				}
			}
		}
		return err
	}
	if err := utils.CheckRespStatus(resp); err != nil {
		if resp.StatusCode() == http.StatusTooManyRequests {
			if isCloudflareRateLimit(resp) {
				noteCloudflareRateLimit()
				err = fmt.Errorf("%w: %w", ErrCloudflareRateLimit, err)
			} else if !clientInCooldown(cli) {
				setClientCooldown(cli, cooldownFromResponse(resp))
			}
		} else if resp.StatusCode() == http.StatusUnauthorized {
			if GetClientError(cli) == nil {
				SetClientError(cli, err)
			}
		}
		return err
	}
	trimmed := bytes.TrimSpace(resp.Body())
	if len(trimmed) == 0 || !gjson.ValidBytes(trimmed) {
		return ErrInvalidAPIResponse
	}
	resetCloudflareBackoffIfRecovered()
	return nil
}

func isClientReadyForPath(cli *resty.Client, endpointPath string) bool {
	if cli == nil || GetClientError(cli) != nil || clientInCooldown(cli) || cloudflareCooldownRemaining() > 0 {
		return false
	}
	if endpointPath == "" {
		return true
	}
	rl := GetClientRateLimiter(cli)
	return rl == nil || !rl.wouldBlock(endpointPath)
}

func doSingleClientGet(ctx context.Context, client *resty.Client, rawURL string) ([]byte, error) {
	if client == nil {
		return nil, ErrNoAvailableClient
	}
	endpointPath := endpointPathFromURL(rawURL)
	backoff := fetchRetryBaseBackoff
	attempt := 0
	transientAttempts := 0

	for ctx.Err() == nil {
		if err := waitClientReady(ctx, client, endpointPath); err != nil {
			return nil, err
		}

		attempt++
		resp, err := client.R().SetContext(ctx).Get(rawURL)
		if err == nil {
			err = validateGraphQLResponse(client, resp)
		}
		if err == nil {
			return resp.Body(), nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if GetClientError(client) != nil {
			return nil, err
		}
		if isCloudflareRateLimitError(err) {
			transientAttempts = 0
			continue
		}
		if !IsRetryableAPIError(err) {
			return nil, err
		}

		cooldownRem := clientCooldownRemaining(client)
		rlWait := rateLimitWaitDuration(client, endpointPath)
		if cooldownRem > 0 || rlWait > 0 {
			transientAttempts = 0
			log.Warnf("[twitter] Request retry scheduled endpoint=%s account=%s attempt=%d wait=%s error=%q",
				endpointForLog(rawURL), ClientNameForLog(client), attempt, max(cooldownRem, rlWait).Round(time.Millisecond), logging.RedactError(err))
			continue
		}

		if errors.Is(err, ErrWouldBlock) || utils.IsStatusCode(err, http.StatusTooManyRequests) || isExceedPostLimitError(err) {
			transientAttempts = 0
			wait := min(backoff, time.Second)
			log.Warnf("[twitter] Request retry scheduled endpoint=%s account=%s attempt=%d wait=%s error=%q",
				endpointForLog(rawURL), ClientNameForLog(client), attempt, wait.Round(time.Millisecond), logging.RedactError(err))
			if sleepErr := sleepContext(ctx, wait); sleepErr != nil {
				return nil, sleepErr
			}
			backoff = min(backoff*2, fetchRetryMaxBackoff)
			continue
		}

		transientAttempts++
		if fetchMaxTransientAttempts > 0 && transientAttempts >= fetchMaxTransientAttempts {
			log.Warnf("[twitter] Request retry exhausted endpoint=%s account=%s attempts=%d error=%q",
				endpointForLog(rawURL), ClientNameForLog(client), transientAttempts, logging.RedactError(err))
			return nil, err
		}

		log.Warnf("[twitter] Request retry scheduled endpoint=%s account=%s attempt=%d backoff=%s error=%q",
			endpointForLog(rawURL), ClientNameForLog(client), attempt, backoff.Round(time.Millisecond), logging.RedactError(err))
		if sleepErr := sleepContext(ctx, backoff); sleepErr != nil {
			return nil, sleepErr
		}
		backoff = min(backoff*2, fetchRetryMaxBackoff)
	}

	return nil, ctx.Err()
}

func doMFQGet(ctx context.Context, master *resty.Client, additional []*resty.Client, user *User, endpointPath string, rawURL string, stickyClient **resty.Client) ([]byte, error) {
	backoff := fetchRetryBaseBackoff
	attempt := 0
	transientAttempts := 0
	var lastErr error

	for ctx.Err() == nil {
		var cli *resty.Client
		if stickyClient != nil && *stickyClient != nil {
			// Cloudflare 1015 是 IP 级限流：等待全局退避后沿用原账号探测，不轮换账号。
			if err := waitCloudflareCooldown(ctx); err != nil {
				return nil, err
			}
			if isClientReadyForPath(*stickyClient, endpointPath) {
				cli = *stickyClient
			}
		}
		if cli == nil {
			cli = SelectClientMFQ(ctx, master, additional, user, endpointPath)
		}
		if cli == nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if lastErr != nil {
				return nil, fmt.Errorf("%w: %w", ErrNoAvailableClient, lastErr)
			}
			return nil, ErrNoAvailableClient
		}
		if stickyClient != nil {
			*stickyClient = cli
		}

		attempt++
		resp, err := cli.R().SetContext(ctx).Get(rawURL)
		if err == nil {
			err = validateGraphQLResponse(cli, resp)
		}
		if err == nil {
			return resp.Body(), nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		lastErr = err

		if isCloudflareRateLimitError(err) {
			// IP 级限流对每个账号都一样：保留 sticky、不标记账号冷却，等待全局暂停后原账号重试。
			transientAttempts = 0
			log.Debugf("[twitter] Cloudflare IP rate limit (1015) endpoint=%s account=%s; waiting global pause (keep account)",
				endpointForLog(rawURL), ClientNameForLog(cli))
			continue
		}

		if GetClientError(cli) != nil || isAccountFailoverError(err) || errors.Is(err, ErrWouldBlock) || utils.IsStatusCode(err, http.StatusTooManyRequests) {
			transientAttempts = 0
			if stickyClient != nil {
				*stickyClient = nil
			}
			log.Warnf("[twitter] Request failover endpoint=%s account=%s attempt=%d error=%q",
				endpointForLog(rawURL), ClientNameForLog(cli), attempt, logging.RedactError(err))

			isRateLimitErr := utils.IsStatusCode(err, http.StatusTooManyRequests) || isExceedPostLimitError(err)
			if isRateLimitErr && cloudflareCooldownRemaining() <= 0 && !clientInCooldown(cli) {
				setClientCooldown(cli, defaultClientCooldown)
			}
			continue
		}

		if IsRetryableAPIError(err) {
			// 瞬时错误（5xx/超时/非法响应）也应切换到其它可用账号重试，而不是粘在同一个账号上耗尽重试。
			if stickyClient != nil {
				*stickyClient = nil
			}
			transientAttempts++
			if fetchMaxTransientAttempts > 0 && transientAttempts >= fetchMaxTransientAttempts {
				log.Warnf("[twitter] Request retry exhausted endpoint=%s account=%s attempts=%d error=%q",
					endpointForLog(rawURL), ClientNameForLog(cli), transientAttempts, logging.RedactError(err))
				return nil, err
			}
			log.Warnf("[twitter] Request retry scheduled endpoint=%s account=%s attempt=%d backoff=%s error=%q",
				endpointForLog(rawURL), ClientNameForLog(cli), attempt, backoff.Round(time.Millisecond), logging.RedactError(err))
			if sleepErr := sleepContext(ctx, backoff); sleepErr != nil {
				return nil, sleepErr
			}
			backoff = min(backoff*2, fetchRetryMaxBackoff)
			continue
		}

		return nil, err
	}

	return nil, ctx.Err()
}

func isExceedPostLimitError(err error) bool {
	var apiErr *TwitterApiError
	return errors.As(err, &apiErr) && apiErr.Code == ErrExceedPostLimit
}
