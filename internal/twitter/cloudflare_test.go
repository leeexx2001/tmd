package twitter

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
)

const cloudflare1015HTML = `<!doctype html><html><head><title>Access denied | x.com used Cloudflare to restrict access | x.com | Cloudflare</title></head><body><h1>Error <span>1015</span></h1><h2>You are being rate limited</h2><p>The owner of this website (x.com) has banned you temporarily from accessing this website.</p></body></html>`

func TestCloudflare1015DetectionAndGlobalPause(t *testing.T) {
	setupFastRetryTimers(t)
	oldBase, oldMax := cloudflareBackoffBase, cloudflareBackoffMax
	cloudflareBackoffBase = 2 * time.Second
	cloudflareBackoffMax = 4 * time.Second
	resetCloudflareLimitState()
	t.Cleanup(func() {
		cloudflareBackoffBase, cloudflareBackoffMax = oldBase, oldMax
		resetCloudflareLimitState()
	})

	cli := newTestClientWithTransport(t, "cf_1015", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return httpResp(r, http.StatusTooManyRequests, cloudflare1015HTML, "Content-Type", "text/html; charset=UTF-8"), nil
	}))

	_, err := cli.R().Get("https://x.com/i/api/graphql/test/UserMedia")
	if err == nil {
		t.Fatal("expected 429 error")
	}
	if clientInCooldown(cli) {
		t.Fatal("Cloudflare 1015 is IP-level and must not set a per-account cooldown")
	}
	if rem := cloudflareCooldownRemaining(); rem <= time.Second || rem > 2*time.Second {
		t.Fatalf("cloudflare pause remaining = %s, want ~2s", rem)
	}
}

func TestCloudflareBackoffAdaptiveAndResetsOnSuccess(t *testing.T) {
	oldBase, oldMax := cloudflareBackoffBase, cloudflareBackoffMax
	cloudflareBackoffBase = 10 * time.Millisecond
	cloudflareBackoffMax = 25 * time.Millisecond
	resetCloudflareLimitState()
	t.Cleanup(func() {
		cloudflareBackoffBase, cloudflareBackoffMax = oldBase, oldMax
		resetCloudflareLimitState()
	})

	if got := noteCloudflareRateLimit(); got != 10*time.Millisecond {
		t.Fatalf("first backoff = %s, want 10ms", got)
	}
	// 同一退避窗口内的并发命中不升级。
	if got := noteCloudflareRateLimit(); got <= 0 || got > 10*time.Millisecond {
		t.Fatalf("in-window remaining = %s, want <= 10ms and > 0", got)
	}
	time.Sleep(12 * time.Millisecond)
	if got := noteCloudflareRateLimit(); got != 20*time.Millisecond {
		t.Fatalf("second backoff = %s, want 20ms", got)
	}
	time.Sleep(22 * time.Millisecond)
	if got := noteCloudflareRateLimit(); got != 25*time.Millisecond {
		t.Fatalf("capped backoff = %s, want 25ms", got)
	}
	time.Sleep(27 * time.Millisecond)
	resetCloudflareBackoffIfRecovered()
	if got := noteCloudflareRateLimit(); got != 10*time.Millisecond {
		t.Fatalf("backoff after success = %s, want reset to 10ms", got)
	}
}

func TestFetch_Cloudflare1015WaitsGlobalBackoffThenRecovers(t *testing.T) {
	setupFastRetryTimers(t)
	oldBase, oldMax := cloudflareBackoffBase, cloudflareBackoffMax
	cloudflareBackoffBase = 20 * time.Millisecond
	cloudflareBackoffMax = 40 * time.Millisecond
	resetCloudflareLimitState()
	t.Cleanup(func() {
		cloudflareBackoffBase, cloudflareBackoffMax = oldBase, oldMax
		resetCloudflareLimitState()
	})

	var aCalls, bCalls, masterCalls atomic.Int32
	master := newTestClientWithTransport(t, "master_cf_wait", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		masterCalls.Add(1)
		return httpResp(r, http.StatusInternalServerError, `unused`), nil
	}))
	cliA := newTestClientWithTransport(t, "acc_cf_wait_a", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if aCalls.Add(1) == 1 {
			return httpResp(r, http.StatusTooManyRequests, cloudflare1015HTML, "Content-Type", "text/html; charset=UTF-8"), nil
		}
		return httpResp(r, http.StatusOK, `{"data":{"user":{"result":{"__typename":"User","rest_id":"77","core":{"name":"Target","screen_name":"target"},"legacy":{}}}}}`), nil
	}))
	cliB := newTestClientWithTransport(t, "acc_cf_wait_b", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		bCalls.Add(1)
		return httpResp(r, http.StatusOK, `{"data":{"user":{"result":{"__typename":"User","rest_id":"78","core":{"name":"Other","screen_name":"other"},"legacy":{}}}}}`), nil
	}))

	additionalClientCursor.Store(0)
	start := time.Now()
	u, uid, err := GetUserByScreenName(context.Background(), master, []*resty.Client{cliA, cliB}, "target")
	if err != nil {
		t.Fatalf("GetUserByScreenName() error = %v", err)
	}
	if uid != 77 || u.ScreenName != "target" {
		t.Fatalf("unexpected user=%+v uid=%d", u, uid)
	}
	if aCalls.Load() != 2 {
		t.Fatalf("A calls = %d, want 2 (CF 1015 then retry on same account)", aCalls.Load())
	}
	if bCalls.Load() != 0 {
		t.Fatalf("B calls = %d, want 0 (Cloudflare 1015 must not rotate accounts)", bCalls.Load())
	}
	if masterCalls.Load() != 0 {
		t.Fatalf("master calls = %d, want 0", masterCalls.Load())
	}
	if elapsed := time.Since(start); elapsed < 15*time.Millisecond {
		t.Fatalf("elapsed = %s, expected Cloudflare backoff wait", elapsed)
	}
	if clientInCooldown(cliA) {
		t.Fatal("Cloudflare 1015 must not set per-account cooldown")
	}
	if rem := cloudflareCooldownRemaining(); rem != 0 {
		t.Fatalf("cloudflare pause should clear after successful recovery, remaining=%s", rem)
	}
}
