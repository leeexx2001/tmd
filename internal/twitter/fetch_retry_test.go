package twitter

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func httpResp(req *http.Request, status int, body string, headers ...string) *http.Response {
	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		h.Set(headers[i], headers[i+1])
	}
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func setupFastRetryTimers(t *testing.T) {
	t.Helper()
	oldBase := fetchRetryBaseBackoff
	oldMax := fetchRetryMaxBackoff
	oldCooldown := defaultClientCooldown
	oldInsurance := rateLimitInsurance
	fetchRetryBaseBackoff = 5 * time.Millisecond
	fetchRetryMaxBackoff = 20 * time.Millisecond
	defaultClientCooldown = 25 * time.Millisecond
	rateLimitInsurance = 5 * time.Millisecond
	setGlobalCooldownUntil(time.Time{})
	t.Cleanup(func() {
		fetchRetryBaseBackoff = oldBase
		fetchRetryMaxBackoff = oldMax
		defaultClientCooldown = oldCooldown
		rateLimitInsurance = oldInsurance
		setGlobalCooldownUntil(time.Time{})
	})
}

func newTestClientWithTransport(t *testing.T, auth, ct0 string, rt http.RoundTripper) *resty.Client {
	t.Helper()
	cli := newConfiguredClient(auth, ct0)
	cli.SetTransport(rt)
	EnableRateLimit(cli)
	clientScreenNames.Store(cli, auth)
	t.Cleanup(func() {
		clientErrors.Delete(cli)
		clientCooldowns.Delete(cli)
		clientRateLimiters.Delete(cli)
		clientScreenNames.Delete(cli)
	})
	return cli
}

func TestGetLst_Retries429And5xxAndInvalidJSON(t *testing.T) {
	setupFastRetryTimers(t)

	var calls atomic.Int32
	cli := newTestClientWithTransport(t, "master", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		n := calls.Add(1)
		switch n {
		case 1:
			return httpResp(r, http.StatusTooManyRequests, `Too Many Requests`), nil
		case 2:
			return httpResp(r, http.StatusServiceUnavailable, `Service Unavailable`), nil
		case 3:
			return httpResp(r, http.StatusOK, ``), nil // truncated/empty 200
		default:
			return httpResp(r, http.StatusOK, `{"data":{"list":{"id_str":"42","member_count":5,"name":"Art"}}}`), nil
		}
	}))

	lst, err := GetLst(context.Background(), cli, 42)
	if err != nil {
		t.Fatalf("GetLst() error = %v", err)
	}
	if lst.Id != 42 || lst.Name != "Art" || lst.MemberCount != 5 {
		t.Fatalf("unexpected list = %+v", lst)
	}
	if calls.Load() != 4 {
		t.Fatalf("calls = %d, want 4", calls.Load())
	}

	// Permanent missing list fails fast without retrying.
	var notFoundCalls atomic.Int32
	cliNotFound := newTestClientWithTransport(t, "master2", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		notFoundCalls.Add(1)
		return httpResp(r, http.StatusOK, `{"data":{"list":null}}`), nil
	}))
	_, err = GetLst(context.Background(), cliNotFound, 999)
	if !errors.Is(err, ErrListNotFound) {
		t.Fatalf("expected ErrListNotFound, got %v", err)
	}
	if notFoundCalls.Load() != 1 {
		t.Fatalf("expected 1 call for missing list, got %d", notFoundCalls.Load())
	}
}

func TestGetMembers_RetriesPerPageWithoutLosingProgress(t *testing.T) {
	setupFastRetryTimers(t)

	var calls atomic.Int32
	cli := newTestClientWithTransport(t, "master", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		n := calls.Add(1)
		vars := r.URL.Query().Get("variables")
		switch {
		case n == 1:
			return httpResp(r, http.StatusOK, `{
				"data":{"list":{"members_timeline":{"timeline":{"instructions":[{"type":"TimelineAddEntries","entries":[
					{"content":{"entryType":"TimelineTimelineItem","itemContent":{"user_results":{"result":{"__typename":"User","rest_id":"1","core":{"name":"U1","screen_name":"u1"},"legacy":{}}}}}},
					{"content":{"entryType":"TimelineTimelineCursor","cursorType":"Bottom","value":"cur2"}}
				]}]}}}}
			}`), nil
		case n == 2:
			if !strings.Contains(vars, `"cursor":"cur2"`) {
				t.Errorf("page 2 expected cursor cur2, got %s", vars)
			}
			return httpResp(r, http.StatusTooManyRequests, `Too Many Requests`), nil
		case n == 3:
			if !strings.Contains(vars, `"cursor":"cur2"`) {
				t.Errorf("page 2 retry expected cursor cur2, got %s", vars)
			}
			return httpResp(r, http.StatusOK, `{
				"data":{"list":{"members_timeline":{"timeline":{"instructions":[{"type":"TimelineAddEntries","entries":[
					{"content":{"entryType":"TimelineTimelineItem","itemContent":{"user_results":{"result":{"__typename":"User","rest_id":"2","core":{"name":"U2","screen_name":"u2"},"legacy":{}}}}}},
					{"content":{"entryType":"TimelineTimelineCursor","cursorType":"Bottom","value":"cur3"}}
				]}]}}}}
			}`), nil
		case n == 4:
			if !strings.Contains(vars, `"cursor":"cur3"`) {
				t.Errorf("page 3 expected cursor cur3, got %s", vars)
			}
			return httpResp(r, http.StatusBadGateway, `Bad Gateway`), nil
		default:
			if !strings.Contains(vars, `"cursor":"cur3"`) {
				t.Errorf("page 3 retry expected cursor cur3, got %s", vars)
			}
			return httpResp(r, http.StatusOK, `{
				"data":{"list":{"members_timeline":{"timeline":{"instructions":[{"type":"TimelineAddEntries","entries":[
					{"content":{"entryType":"TimelineTimelineItem","itemContent":{"user_results":{"result":{"__typename":"User","rest_id":"3","core":{"name":"U3","screen_name":"u3"},"legacy":{}}}}}}
				]}]}}}}
			}`), nil
		}
	}))

	lst := &List{Id: 100, Name: "L"}
	res, err := lst.GetMembers(context.Background(), cli)
	if err != nil {
		t.Fatalf("GetMembers() error = %v", err)
	}
	if len(res.Users) != 3 {
		t.Fatalf("got %d users, want 3 (no lost pages)", len(res.Users))
	}
	if res.Users[0].ScreenName != "u1" || res.Users[1].ScreenName != "u2" || res.Users[2].ScreenName != "u3" {
		t.Fatalf("unexpected users: %+v", res.Users)
	}
}

func TestGetUserByScreenName_FailoverAndUnavailableSemantics(t *testing.T) {
	setupFastRetryTimers(t)

	t.Run("429 on A fails over to B immediately", func(t *testing.T) {
		var aCalls, bCalls atomic.Int32
		master := newTestClientWithTransport(t, "master", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return httpResp(r, http.StatusInternalServerError, `should not be needed`), nil
		}))
		cliA := newTestClientWithTransport(t, "accA", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			aCalls.Add(1)
			return httpResp(r, http.StatusTooManyRequests, `Too Many Requests`), nil
		}))
		cliB := newTestClientWithTransport(t, "accB", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			bCalls.Add(1)
			return httpResp(r, http.StatusOK, `{"data":{"user":{"result":{"__typename":"User","rest_id":"77","core":{"name":"Target","screen_name":"target"},"legacy":{}}}}}`), nil
		}))

		additionalClientCursor.Store(0)
		u, uid, err := GetUserByScreenName(context.Background(), master, []*resty.Client{cliA, cliB}, "target")
		if err != nil {
			t.Fatalf("GetUserByScreenName() error = %v", err)
		}
		if uid != 77 || u.ScreenName != "target" {
			t.Fatalf("unexpected user=%+v uid=%d", u, uid)
		}
		if aCalls.Load() != 1 || bCalls.Load() != 1 {
			t.Fatalf("expected A=1 B=1, got A=%d B=%d", aCalls.Load(), bCalls.Load())
		}
	})

	t.Run("fatal code 64 on A marks A unavailable and fails over to B", func(t *testing.T) {
		master := newTestClientWithTransport(t, "master2", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return httpResp(r, http.StatusOK, `{}`), nil
		}))
		cliA := newTestClientWithTransport(t, "accA2", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return httpResp(r, http.StatusForbidden, `{"errors":[{"code":64,"message":"Suspended"}]}`), nil
		}))
		cliB := newTestClientWithTransport(t, "accB2", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return httpResp(r, http.StatusOK, `{"data":{"user":{"result":{"__typename":"User","rest_id":"88","core":{"name":"Ok","screen_name":"okuser"},"legacy":{}}}}}`), nil
		}))

		additionalClientCursor.Store(0)
		u, uid, err := GetUserByScreenName(context.Background(), master, []*resty.Client{cliA, cliB}, "okuser")
		if err != nil {
			t.Fatalf("GetUserByScreenName() error = %v", err)
		}
		if uid != 88 || u.ScreenName != "okuser" {
			t.Fatalf("unexpected user=%+v uid=%d", u, uid)
		}
		if GetClientError(cliA) == nil {
			t.Fatal("expected cliA to be marked unavailable")
		}
	})

	t.Run("UserUnavailable returns ErrUserUnavailable without retry", func(t *testing.T) {
		var calls atomic.Int32
		master := newTestClientWithTransport(t, "master3", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			return httpResp(r, http.StatusOK, `{"data":{"user":{"result":{"__typename":"UserUnavailable","rest_id":"55"}}}}`), nil
		}))

		_, uid, err := GetUserByScreenName(context.Background(), master, nil, "gone")
		if !IsUserUnavailableError(err) {
			t.Fatalf("expected IsUserUnavailableError=true, got err=%v", err)
		}
		if uid != 55 {
			t.Fatalf("uid = %d, want 55", uid)
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1", calls.Load())
		}
	})

	t.Run("all clients permanently dead returns ErrNoAvailableClient and not UserUnavailable", func(t *testing.T) {
		master := newTestClientWithTransport(t, "master4", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return httpResp(r, http.StatusUnauthorized, `Unauthorized`), nil
		}))
		_, _, err := GetUserByScreenName(context.Background(), master, nil, "anyone")
		if !errors.Is(err, ErrNoAvailableClient) {
			t.Fatalf("expected ErrNoAvailableClient, got %v", err)
		}
		if IsUserUnavailableError(err) {
			t.Fatalf("ErrNoAvailableClient must not satisfy IsUserUnavailableError")
		}
	})
}

func TestGetUserByScreenName_RelationshipUsesMasterPerspective(t *testing.T) {
	setupFastRetryTimers(t)

	userBody := func(protected, following, muting, blocking bool) string {
		return fmt.Sprintf(`{"data":{"user":{"result":{"__typename":"User","rest_id":"123","core":{"name":"Target","screen_name":"target"},"legacy":{"protected":%t,"following":%t,"muting":%t,"blocking":%t,"media_count":5}}}}}`,
			protected, following, muting, blocking)
	}

	t.Run("protected account follows master perspective", func(t *testing.T) {
		var masterCalls, addCalls atomic.Int32
		master := newTestClientWithTransport(t, "master_rel", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			masterCalls.Add(1)
			return httpResp(r, http.StatusOK, userBody(true, true, false, false)), nil
		}))
		additional := newTestClientWithTransport(t, "acc_rel", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			addCalls.Add(1)
			return httpResp(r, http.StatusOK, userBody(true, false, false, false)), nil
		}))

		additionalClientCursor.Store(0)
		u, _, err := GetUserByScreenName(context.Background(), master, []*resty.Client{additional}, "target")
		if err != nil {
			t.Fatalf("GetUserByScreenName() error = %v", err)
		}
		if u.Followstate != FS_FOLLOWING || !u.IsVisiable() {
			t.Fatalf("expected master following state, got followstate=%v visible=%t", u.Followstate, u.IsVisiable())
		}
		if addCalls.Load() != 1 || masterCalls.Load() != 1 {
			t.Fatalf("expected add=1 master=1, got add=%d master=%d", addCalls.Load(), masterCalls.Load())
		}
	})

	t.Run("protected account unfollowed by master stays skipped", func(t *testing.T) {
		master := newTestClientWithTransport(t, "master_rel2", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return httpResp(r, http.StatusOK, userBody(true, false, false, false)), nil
		}))
		additional := newTestClientWithTransport(t, "acc_rel2", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return httpResp(r, http.StatusOK, userBody(true, false, false, false)), nil
		}))

		additionalClientCursor.Store(0)
		u, _, err := GetUserByScreenName(context.Background(), master, []*resty.Client{additional}, "target")
		if err != nil {
			t.Fatalf("GetUserByScreenName() error = %v", err)
		}
		if u.Followstate != FS_UNFOLLOW || u.IsVisiable() {
			t.Fatalf("expected master unfollow state, got followstate=%v visible=%t", u.Followstate, u.IsVisiable())
		}
	})

	t.Run("mute or block from additional is rechecked on master", func(t *testing.T) {
		master := newTestClientWithTransport(t, "master_rel3", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return httpResp(r, http.StatusOK, userBody(false, false, false, false)), nil
		}))
		additional := newTestClientWithTransport(t, "acc_rel3", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return httpResp(r, http.StatusOK, userBody(false, false, true, true)), nil
		}))

		additionalClientCursor.Store(0)
		u, _, err := GetUserByScreenName(context.Background(), master, []*resty.Client{additional}, "target")
		if err != nil {
			t.Fatalf("GetUserByScreenName() error = %v", err)
		}
		if u.Muting || u.Blocking {
			t.Fatalf("expected master perspective to clear extra-account mute/block")
		}
	})

	t.Run("plain public account does not hit master again", func(t *testing.T) {
		var masterCalls atomic.Int32
		master := newTestClientWithTransport(t, "master_rel4", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			masterCalls.Add(1)
			return httpResp(r, http.StatusInternalServerError, `unexpected`), nil
		}))
		additional := newTestClientWithTransport(t, "acc_rel4", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return httpResp(r, http.StatusOK, userBody(false, false, false, false)), nil
		}))

		additionalClientCursor.Store(0)
		u, _, err := GetUserByScreenName(context.Background(), master, []*resty.Client{additional}, "target")
		if err != nil {
			t.Fatalf("GetUserByScreenName() error = %v", err)
		}
		if masterCalls.Load() != 0 {
			t.Fatalf("master calls = %d, want 0", masterCalls.Load())
		}
		if u.IsProtected || u.Muting || u.Blocking {
			t.Fatalf("unexpected relationship flags: %+v", u)
		}
	})
}

func TestGetMediasWithPool_PerPageFailoverAndProtectedCooldown(t *testing.T) {
	setupFastRetryTimers(t)

	pageBody := func(tweetID string, nextCursor string) string {
		cursorEntry := ""
		if nextCursor != "" {
			cursorEntry = `,{"content":{"entryType":"TimelineTimelineCursor","cursorType":"Bottom","value":"` + nextCursor + `"}}`
		}
		return `{
			"data":{"user":{"result":{"timeline_v2":{"timeline":{"instructions":[{"type":"TimelineAddEntries","entries":[
				{"content":{"entryType":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{
					"__typename":"Tweet","rest_id":"` + tweetID + `",
					"legacy":{"created_at":"Mon Jan 02 15:04:05 +0000 2026","full_text":"pic","extended_entities":{"media":[{"type":"photo","media_url_https":"https://pbs.twimg.com/media/` + tweetID + `.jpg"}]}},
					"core":{"user_results":{"result":{"__typename":"User","rest_id":"1","core":{"name":"Author","screen_name":"author"},"legacy":{}}}}
				}}}}}
				` + cursorEntry + `
			]}]}}}}}
		}`
	}

	t.Run("3-page fetch switches account on page 2 429 without losing page 1", func(t *testing.T) {
		master := newTestClientWithTransport(t, "master_m", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return httpResp(r, http.StatusInternalServerError, `unused`), nil
		}))
		cliA := newTestClientWithTransport(t, "accA_m", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			vars := r.URL.Query().Get("variables")
			if strings.Contains(vars, `"cursor":""`) {
				return httpResp(r, http.StatusOK, pageBody("101", "c2")), nil
			}
			return httpResp(r, http.StatusTooManyRequests, `Too Many Requests`), nil
		}))
		cliB := newTestClientWithTransport(t, "accB_m", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			vars := r.URL.Query().Get("variables")
			if strings.Contains(vars, `"cursor":"c2"`) {
				return httpResp(r, http.StatusOK, pageBody("102", "c3")), nil
			}
			if strings.Contains(vars, `"cursor":"c3"`) {
				return httpResp(r, http.StatusOK, pageBody("103", "")), nil
			}
			return httpResp(r, http.StatusBadRequest, `unexpected cursor: `+vars), nil
		}))

		additionalClientCursor.Store(0)
		u := &User{Id: 1, ScreenName: "author"}
		tweets, err := u.GetMediasWithPool(context.Background(), master, []*resty.Client{cliA, cliB}, nil)
		if err != nil {
			t.Fatalf("GetMediasWithPool() error = %v", err)
		}
		if len(tweets) != 3 {
			t.Fatalf("got %d tweets, want 3", len(tweets))
		}
	})

	t.Run("protected user waits cooldown on master and retries same page", func(t *testing.T) {
		var calls atomic.Int32
		master := newTestClientWithTransport(t, "master_p", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			n := calls.Add(1)
			vars := r.URL.Query().Get("variables")
			switch n {
			case 1:
				return httpResp(r, http.StatusOK, pageBody("201", "p2")), nil
			case 2:
				return httpResp(r, http.StatusTooManyRequests, `Too Many Requests`), nil
			default:
				if !strings.Contains(vars, `"cursor":"p2"`) {
					t.Errorf("expected cursor p2 on retry, got %s", vars)
				}
				return httpResp(r, http.StatusOK, pageBody("202", "")), nil
			}
		}))

		u := &User{Id: 2, ScreenName: "priv", IsProtected: true, Followstate: FS_FOLLOWING}
		tweets, err := u.GetMediasWithPool(context.Background(), master, nil, nil)
		if err != nil {
			t.Fatalf("GetMediasWithPool() error = %v", err)
		}
		if len(tweets) != 2 {
			t.Fatalf("got %d tweets, want 2", len(tweets))
		}
	})

	t.Run("code 88 puts client into cooldown instead of permanent error", func(t *testing.T) {
		var calls atomic.Int32
		master := newTestClientWithTransport(t, "master_88", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				return httpResp(r, http.StatusOK, `{"errors":[{"extensions":{"code":88},"message":"Rate limit exceeded"}]}`), nil
			}
			return httpResp(r, http.StatusOK, pageBody("301", "")), nil
		}))

		u := &User{Id: 3, ScreenName: "u88"}
		tweets, err := u.GetMediasWithPool(context.Background(), master, nil, nil)
		if err != nil {
			t.Fatalf("GetMediasWithPool() error = %v", err)
		}
		if len(tweets) != 1 || tweets[0].Id != 301 {
			t.Fatalf("unexpected tweets: %+v", tweets)
		}
		if GetClientError(master) != nil {
			t.Fatal("code 88 must not permanently mark client errored")
		}
	})
}

func TestSetClientAuth_ClearsErrorAndCooldown(t *testing.T) {
	cli := resty.New()
	t.Cleanup(func() {
		clientErrors.Delete(cli)
		clientCooldowns.Delete(cli)
	})

	SetClientError(cli, errors.New("expired"))
	setClientCooldown(cli, time.Minute)
	if GetClientError(cli) == nil || !clientInCooldown(cli) {
		t.Fatal("expected error and cooldown to be set before re-auth")
	}

	SetClientAuth(cli, "new_auth", "new_ct0")
	if GetClientError(cli) != nil {
		t.Fatal("SetClientAuth should clear clientErrors")
	}
	if clientInCooldown(cli) {
		t.Fatal("SetClientAuth should clear clientCooldowns")
	}
}

func TestFetchRetry_RespectsContextCancel(t *testing.T) {
	setupFastRetryTimers(t)
	defaultClientCooldown = time.Hour

	cli := newTestClientWithTransport(t, "master_ctx", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return httpResp(r, http.StatusTooManyRequests, `Too Many Requests`, "Retry-After", "3600"), nil
	}))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	_, err := GetLst(ctx, cli, 123)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
}

func TestFetchRetry_JSONBody401EvictsAndFailsOver(t *testing.T) {
	setupFastRetryTimers(t)

	t.Run("non-fatal API code in 401 body evicts A and fails over to B", func(t *testing.T) {
		var aCalls, bCalls atomic.Int32
		master := newTestClientWithTransport(t, "master_401_nf", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return httpResp(r, http.StatusInternalServerError, `unused`), nil
		}))
		cliA := newTestClientWithTransport(t, "accA_401_nf", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			aCalls.Add(1)
			return httpResp(r, http.StatusUnauthorized, `{"errors":[{"code":135,"message":"Could not authenticate you"}]}`), nil
		}))
		cliB := newTestClientWithTransport(t, "accB_401_nf", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			bCalls.Add(1)
			return httpResp(r, http.StatusOK, `{"data":{"user":{"result":{"__typename":"User","rest_id":"91","core":{"name":"Ok","screen_name":"ok401"},"legacy":{}}}}}`), nil
		}))

		additionalClientCursor.Store(0)
		u, uid, err := GetUserByScreenName(context.Background(), master, []*resty.Client{cliA, cliB}, "ok401")
		if err != nil {
			t.Fatalf("GetUserByScreenName() error = %v", err)
		}
		if uid != 91 || u.ScreenName != "ok401" {
			t.Fatalf("unexpected user=%+v uid=%d", u, uid)
		}
		if aCalls.Load() != 1 || bCalls.Load() != 1 {
			t.Fatalf("expected A=1 B=1, got A=%d B=%d", aCalls.Load(), bCalls.Load())
		}
		if GetClientError(cliA) == nil {
			t.Fatal("expected cliA to be marked unavailable on JSON 401")
		}
	})

	t.Run("retryable API code in 401 body does not loop on A and fails over to B", func(t *testing.T) {
		var aCalls, bCalls atomic.Int32
		master := newTestClientWithTransport(t, "master_401_ret", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return httpResp(r, http.StatusInternalServerError, `unused`), nil
		}))
		cliA := newTestClientWithTransport(t, "accA_401_ret", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			aCalls.Add(1)
			return httpResp(r, http.StatusUnauthorized, `{"errors":[{"code":0,"message":"Dependency error"}]}`), nil
		}))
		cliB := newTestClientWithTransport(t, "accB_401_ret", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			bCalls.Add(1)
			return httpResp(r, http.StatusOK, `{"data":{"user":{"result":{"__typename":"User","rest_id":"92","core":{"name":"Ok2","screen_name":"ok402"},"legacy":{}}}}}`), nil
		}))

		additionalClientCursor.Store(0)
		u, uid, err := GetUserByScreenName(context.Background(), master, []*resty.Client{cliA, cliB}, "ok402")
		if err != nil {
			t.Fatalf("GetUserByScreenName() error = %v", err)
		}
		if uid != 92 || u.ScreenName != "ok402" {
			t.Fatalf("unexpected user=%+v uid=%d", u, uid)
		}
		if aCalls.Load() != 1 || bCalls.Load() != 1 {
			t.Fatalf("expected A=1 B=1, got A=%d B=%d", aCalls.Load(), bCalls.Load())
		}
		if GetClientError(cliA) == nil {
			t.Fatal("expected cliA to be marked unavailable on retryable-code JSON 401")
		}
	})

	t.Run("single client terminates immediately on retryable-code JSON 401", func(t *testing.T) {
		var calls atomic.Int32
		cli := newTestClientWithTransport(t, "single_401_ret", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			return httpResp(r, http.StatusUnauthorized, `{"errors":[{"code":0,"message":"Dependency error"}]}`), nil
		}))

		_, err := GetLst(context.Background(), cli, 123)
		if err == nil {
			t.Fatal("expected error on 401")
		}
		if calls.Load() != 1 {
			t.Fatalf("expected 1 call without resty/outer retry, got %d", calls.Load())
		}
		if GetClientError(cli) == nil {
			t.Fatal("expected single client to be marked unavailable on JSON 401")
		}
	})
}

func TestFetchRetry_TransientAttemptCapAndRateLimitUnbounded(t *testing.T) {
	setupFastRetryTimers(t)
	oldCap := fetchMaxTransientAttempts
	fetchMaxTransientAttempts = 3
	t.Cleanup(func() { fetchMaxTransientAttempts = oldCap })

	t.Run("single client stops after fetchMaxTransientAttempts on permanent 200 HTML", func(t *testing.T) {
		var calls atomic.Int32
		cli := newTestClientWithTransport(t, "single_html", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			return httpResp(r, http.StatusOK, `<html><body>proxy error</body></html>`), nil
		}))

		_, err := GetLst(context.Background(), cli, 123)
		if !errors.Is(err, ErrInvalidAPIResponse) {
			t.Fatalf("expected ErrInvalidAPIResponse, got %v", err)
		}
		if calls.Load() != 3 {
			t.Fatalf("calls = %d, want 3", calls.Load())
		}
	})

	t.Run("MFQ stops after fetchMaxTransientAttempts on permanent 500", func(t *testing.T) {
		var calls atomic.Int32
		master := newTestClientWithTransport(t, "master_500", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			return httpResp(r, http.StatusInternalServerError, `Internal Server Error`), nil
		}))

		_, _, err := GetUserByScreenName(context.Background(), master, nil, "anyone")
		if err == nil {
			t.Fatal("expected error on permanent 500")
		}
		if calls.Load() != int32(3*6) {
			// Each outer attempt invokes resty (1 initial + 5 retries = 6 HTTP calls).
			t.Fatalf("calls = %d, want %d", calls.Load(), 3*6)
		}
	})

	t.Run("429 retries exceed fetchMaxTransientAttempts without giving up", func(t *testing.T) {
		var calls atomic.Int32
		cli := newTestClientWithTransport(t, "single_429", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if calls.Add(1) <= 5 {
				return httpResp(r, http.StatusTooManyRequests, `Too Many Requests`), nil
			}
			return httpResp(r, http.StatusOK, `{"data":{"list":{"id_str":"77","member_count":1,"name":"RL"}}}`), nil
		}))

		lst, err := GetLst(context.Background(), cli, 77)
		if err != nil {
			t.Fatalf("GetLst() error = %v", err)
		}
		if lst.Id != 77 || lst.Name != "RL" {
			t.Fatalf("unexpected list = %+v", lst)
		}
		if calls.Load() != 6 {
			t.Fatalf("calls = %d, want 6", calls.Load())
		}
	})
}

func TestFollowUser_CapsTransientRetries(t *testing.T) {
	setupFastRetryTimers(t)
	oldCap := fetchMaxTransientAttempts
	fetchMaxTransientAttempts = 2
	t.Cleanup(func() { fetchMaxTransientAttempts = oldCap })

	var calls atomic.Int32
	cli := newTestClientWithTransport(t, "follow_cap", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return httpResp(r, http.StatusInternalServerError, `Internal Server Error`), nil
	}))

	err := FollowUser(context.Background(), cli, &User{Id: 42, ScreenName: "target"})
	if err == nil {
		t.Fatal("expected error after transient retry cap")
	}
	if calls.Load() != 2*6 {
		t.Fatalf("calls = %d, want %d", calls.Load(), 2*6)
	}
}

func TestMFQTransientErrorFailsOverToHealthyAccount(t *testing.T) {
	setupFastRetryTimers(t)

	var aCalls, bCalls, masterCalls atomic.Int32
	master := newTestClientWithTransport(t, "master_transient", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		masterCalls.Add(1)
		return httpResp(r, http.StatusInternalServerError, `unused`), nil
	}))
	cliA := newTestClientWithTransport(t, "acc_transient_a", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		aCalls.Add(1)
		return httpResp(r, http.StatusInternalServerError, `Internal Server Error`), nil
	}))
	cliB := newTestClientWithTransport(t, "acc_transient_b", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		bCalls.Add(1)
		return httpResp(r, http.StatusOK, `{"data":{"user":{"result":{"__typename":"User","rest_id":"77","core":{"name":"Target","screen_name":"target"},"legacy":{}}}}}`), nil
	}))

	additionalClientCursor.Store(0)
	u, uid, err := GetUserByScreenName(context.Background(), master, []*resty.Client{cliA, cliB}, "target")
	if err != nil {
		t.Fatalf("GetUserByScreenName() error = %v", err)
	}
	if uid != 77 || u.ScreenName != "target" {
		t.Fatalf("unexpected user=%+v uid=%d", u, uid)
	}
	if aCalls.Load() == 0 || bCalls.Load() != 1 {
		t.Fatalf("expected failover to healthy account B, got A=%d B=%d", aCalls.Load(), bCalls.Load())
	}
	if masterCalls.Load() != 0 {
		t.Fatalf("master calls = %d, want 0", masterCalls.Load())
	}
}

func TestGetMediasWithPool_PreservesPartialPagesOnRetryCapExhaustion(t *testing.T) {
	setupFastRetryTimers(t)
	oldCap := fetchMaxTransientAttempts
	fetchMaxTransientAttempts = 1
	t.Cleanup(func() { fetchMaxTransientAttempts = oldCap })

	pageBody := func(tweetID string, nextCursor string) string {
		cursorEntry := ""
		if nextCursor != "" {
			cursorEntry = `,{"content":{"entryType":"TimelineTimelineCursor","cursorType":"Bottom","value":"` + nextCursor + `"}}`
		}
		return `{
			"data":{"user":{"result":{"timeline_v2":{"timeline":{"instructions":[{"type":"TimelineAddEntries","entries":[
				{"content":{"entryType":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{
					"__typename":"Tweet","rest_id":"` + tweetID + `",
					"legacy":{"created_at":"Mon Jan 02 15:04:05 +0000 2026","full_text":"pic","extended_entities":{"media":[{"type":"photo","media_url_https":"https://pbs.twimg.com/media/` + tweetID + `.jpg"}]}},
					"core":{"user_results":{"result":{"__typename":"User","rest_id":"1","core":{"name":"Author","screen_name":"author"},"legacy":{}}}}
				}}}}}
				` + cursorEntry + `
			]}]}}}}}
		}`
	}

	master := newTestClientWithTransport(t, "master_partial", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		vars := r.URL.Query().Get("variables")
		if strings.Contains(vars, `"cursor":""`) {
			return httpResp(r, http.StatusOK, pageBody("501", "c2")), nil
		}
		if strings.Contains(vars, `"cursor":"c2"`) {
			return httpResp(r, http.StatusInternalServerError, `Internal Server Error`), nil
		}
		return httpResp(r, http.StatusBadRequest, `unexpected cursor: `+vars), nil
	}))

	additionalClientCursor.Store(0)
	u := &User{Id: 1, ScreenName: "author"}
	tweets, err := u.GetMediasWithPool(context.Background(), master, nil, nil)
	if err == nil {
		t.Fatal("expected error after retry cap exhaustion on page 2")
	}
	if len(tweets) != 1 || tweets[0].Id != 501 {
		t.Fatalf("partial page lost: got %d tweets (first id may be 501)", len(tweets))
	}
}

func TestGetMembers_PreservesPartialUsersOnRetryCapExhaustion(t *testing.T) {
	setupFastRetryTimers(t)
	oldCap := fetchMaxTransientAttempts
	fetchMaxTransientAttempts = 1
	t.Cleanup(func() { fetchMaxTransientAttempts = oldCap })

	pageBody := func(nextCursor string) string {
		cursorEntry := ""
		if nextCursor != "" {
			cursorEntry = `,{"content":{"entryType":"TimelineTimelineCursor","cursorType":"Bottom","value":"` + nextCursor + `"}}`
		}
		return `{
			"data":{"list":{"members_timeline":{"timeline":{"instructions":[{"type":"TimelineAddEntries","entries":[
				{"content":{"entryType":"TimelineTimelineItem","itemContent":{"user_results":{"result":{"__typename":"User","rest_id":"1","core":{"name":"U1","screen_name":"u1"},"legacy":{}}}}}}` + cursorEntry + `
			]}]}}}}
		}`
	}

	var pageCalls atomic.Int32
	master := newTestClientWithTransport(t, "master_members_partial", "ct0", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		vars := r.URL.Query().Get("variables")
		if strings.Contains(vars, `"cursor":""`) {
			pageCalls.Add(1)
			return httpResp(r, http.StatusOK, pageBody("cur2")), nil
		}
		if strings.Contains(vars, `"cursor":"cur2"`) {
			return httpResp(r, http.StatusInternalServerError, `Internal Server Error`), nil
		}
		return httpResp(r, http.StatusBadRequest, `unexpected cursor: `+vars), nil
	}))

	lst := &List{Id: 100, Name: "L"}
	res, err := lst.GetMembers(context.Background(), master)
	if err == nil {
		t.Fatal("expected error after retry cap exhaustion on page 2")
	}
	if res == nil || len(res.Users) != 1 || res.Users[0].ScreenName != "u1" {
		t.Fatalf("partial members lost: %+v", res)
	}
	if pageCalls.Load() != 1 {
		t.Fatalf("page1 calls = %d, want 1", pageCalls.Load())
	}
}
