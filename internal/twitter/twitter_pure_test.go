package twitter

import (
	"errors"
	"testing"

	"github.com/tidwall/gjson"
)

// ==================== CheckApiResp 测试 ====================

func TestCheckApiResp_NoErrors(t *testing.T) {
	body := []byte(`{"data": {"id": "123"}}`)
	err := CheckApiResp(body)
	if err != nil {
		t.Errorf("expected nil, got %v", err)
	}
}

func TestCheckApiResp_EmptyBody(t *testing.T) {
	err := CheckApiResp([]byte(`{}`))
	if err != nil {
		t.Errorf("expected nil for empty body, got %v", err)
	}
}

func TestCheckApiResp_WithErrors(t *testing.T) {
	// Twitter API error responses use extensions.code, not direct code field
	body := []byte(`{"errors": [{"extensions": {"code": 326}, "message": "Account locked"}]}`)
	err := CheckApiResp(body)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if te, ok := err.(*TwitterApiError); ok {
		if te.Code != 326 {
			t.Errorf("expected code 326, got %d", te.Code)
		}
	} else {
		t.Errorf("expected *TwitterApiError, got %T", err)
	}
}

func TestCheckApiResp_ErrorCode214WithData(t *testing.T) {
	body := []byte(`{"data": {"id": "123"}, "errors": [{"extensions": {"code": 214}, "message": "Some warning"}]}`)
	err := CheckApiResp(body)
	if err != nil {
		t.Errorf("expected nil for code 214 with data, got %v", err)
	}
}

func TestCheckApiResp_ErrorCode214NoData(t *testing.T) {
	body := []byte(`{"errors": [{"extensions": {"code": 214}, "message": "Auth failed"}]}`)
	err := CheckApiResp(body)
	if err == nil {
		t.Fatal("expected error for code 214 without data, got nil")
	}
}
func TestCheckApiResp_NoCodeInExtensions(t *testing.T) {
	// errors array exists but no extensions.code field
	body := []byte(`{"errors": [{"message": "some error"}]}`)
	err := CheckApiResp(body)
	if err == nil {
		t.Error("expected error when errors array exists")
	}
}

// ==================== NewTwitterApiError / Error 测试 ====================

func TestNewTwitterApiError_FormatsCodeAndMessage(t *testing.T) {
	raw := `{"errors": [{"extensions": {"code": 88}, "message": "Rate limit exceeded"}]}`
	err := NewTwitterApiError(88, raw)
	got := err.Error()
	expected := "Twitter API error (code 88): Rate limit exceeded"
	if got != expected {
		t.Errorf("Error() = %q, want %q", got, expected)
	}
}

func TestNewTwitterApiError_FallbackMessage(t *testing.T) {
	err := NewTwitterApiError(999, `{}`)
	got := err.Error()
	expected := "Twitter API error (code 999): unknown error"
	if got != expected {
		t.Errorf("Error() = %q, want %q", got, expected)
	}
}

func TestNewTwitterApiError_EmptyRaw(t *testing.T) {
	err := NewTwitterApiError(0, "")
	if err.Code != 0 {
		t.Errorf("expected code 0, got %d", err.Code)
	}
}

// ==================== User 纯方法测试 ====================

func TestUser_Title(t *testing.T) {
	tests := []struct {
		name string
		user User
		want string
	}{
		{
			name: "normal user",
			user: User{Name: "Alice", ScreenName: "alice123"},
			want: "Alice(alice123)",
		},
		{
			name: "empty name",
			user: User{Name: "", ScreenName: "user"},
			want: "(user)",
		},
		{
			name: "empty screenName",
			user: User{Name: "Bob", ScreenName: ""},
			want: "Bob()",
		},
		{
			name: "unicode name",
			user: User{Name: "张三", ScreenName: "zhangsan"},
			want: "张三(zhangsan)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.user.Title()
			if got != tt.want {
				t.Errorf("Title() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestUser_IsVisiable_Following(t *testing.T) {
	u := User{
		IsProtected: true,
		Followstate: FS_FOLLOWING,
	}
	if !u.IsVisiable() {
		t.Error("expected IsVisiable()=true for followed protected user")
	}
}

func TestUser_IsVisiable_NotProtected(t *testing.T) {
	u := User{
		IsProtected: false,
		Followstate: FS_UNFOLLOW,
	}
	if !u.IsVisiable() {
		t.Error("expected IsVisiable()=true for non-protected user")
	}
}

func TestUser_IsVisiable_ProtectedUnfollowed(t *testing.T) {
	u := User{
		IsProtected: true,
		Followstate: FS_UNFOLLOW,
	}
	if u.IsVisiable() {
		t.Error("expected IsVisiable()=false for protected unfollowed user")
	}
}

// ==================== FollowState 常量测试 ====================

func TestFollowState_Constants(t *testing.T) {
	if FS_UNFOLLOW != 0 {
		t.Errorf("FS_UNFOLLOW = %d, want 0", FS_UNFOLLOW)
	}
	if FS_FOLLOWING != 1 {
		t.Errorf("FS_FOLLOWING = %d, want 1", FS_FOLLOWING)
	}
	if FS_REQUESTED != 2 {
		t.Errorf("FS_REQUESTED = %d, want 2", FS_REQUESTED)
	}
}

// ==================== List 纯方法测试 ====================

func TestList_GetId(t *testing.T) {
	l := List{Id: 12345}
	if id := l.GetId(); id != 12345 {
		t.Errorf("GetId() = %d, want 12345", id)
	}
}

func TestList_Title(t *testing.T) {
	l := List{Name: "My List", Id: 999}
	if title := l.Title(); title != "My List(999)" {
		t.Errorf("Title() = %q, want %q", title, "My List(999)")
	}
}

func TestUserFollowing_GetId(t *testing.T) {
	uf := UserFollowing{creator: &User{Id: 42}}
	if id := uf.GetId(); id != -42 {
		t.Errorf("GetId() = %d, want -42", id)
	}
}

func TestUserFollowing_Title(t *testing.T) {
	uf := UserFollowing{creator: &User{ScreenName: "sourceuser"}}
	if title := uf.Title(); title != "sourceuser's Following" {
		t.Errorf("Title() = %q, want %q", title, "sourceuser's Following")
	}
}

func TestUserFollowing_Title_EmptyScreenName(t *testing.T) {
	uf := UserFollowing{creator: &User{ScreenName: ""}}
	title := uf.Title()
	if title == "" {
		t.Error("Title() should not be empty even with empty ScreenName")
	}
}

// ==================== bestVideoVariantURL 测试 ====================

func TestBestVideoVariantURL_PicksMaxBitrate(t *testing.T) {
	// 变体未按码率排序时，显式选择最高码率（旧 @reverse.0 会误选最后一项）。
	variants := gjson.Parse(`[
		{"bitrate": 832000, "content_type": "video/mp4", "url": "https://x.com/v/832k.mp4"},
		{"bitrate": 256000, "content_type": "video/mp4", "url": "https://x.com/v/256k.mp4"},
		{"content_type": "application/x-mpegURL", "url": "https://x.com/v/playlist.m3u8"}
	]`)
	got, _ := videoVariantURLs(variants)
	if got != "https://x.com/v/832k.mp4" {
		t.Errorf("videoVariantURLs() = %q, want max-bitrate mp4", got)
	}
}

func TestBestVideoVariantURL_SkipsPlaylistWhenBitratesExist(t *testing.T) {
	// m3u8 播放列表（无 bitrate）在末尾且最大码率不在末位：旧 @reverse.0
	// 会选中末尾的 m3u8；新逻辑必须跳过播放列表取最高码率 mp4。
	variants := gjson.Parse(`[
		{"bitrate": 1280000, "content_type": "video/mp4", "url": "https://x.com/v/1280k.mp4"},
		{"bitrate": 832000, "content_type": "video/mp4", "url": "https://x.com/v/832k.mp4"},
		{"content_type": "application/x-mpegURL", "url": "https://x.com/v/playlist.m3u8"}
	]`)
	got, _ := videoVariantURLs(variants)
	if got != "https://x.com/v/1280k.mp4" {
		t.Errorf("videoVariantURLs() = %q, want highest-bitrate mp4 (not the trailing playlist)", got)
	}
}

func TestBestVideoVariantURL_FallsBackToLastWithoutBitrate(t *testing.T) {
	// 全无 bitrate（如仅播放列表）时兜底取最后一个 URL，复现旧 @reverse.0 行为。
	variants := gjson.Parse(`[
		{"content_type": "application/x-mpegURL", "url": "https://x.com/v/a.m3u8"},
		{"content_type": "application/x-mpegURL", "url": "https://x.com/v/b.m3u8"}
	]`)
	got, _ := videoVariantURLs(variants)
	if got != "https://x.com/v/b.m3u8" {
		t.Errorf("videoVariantURLs() = %q, want last variant URL", got)
	}
}

func TestBestVideoVariantURL_Empty(t *testing.T) {
	if got, _ := videoVariantURLs(gjson.Parse(`[]`)); got != "" {
		t.Errorf("videoVariantURLs(empty) = %q, want empty", got)
	}
	if got, _ := videoVariantURLs(gjson.Parse(`[{"content_type": "video/mp4"}]`)); got != "" {
		t.Errorf("videoVariantURLs(no urls) = %q, want empty", got)
	}
}

func TestGetUrlsFromMediaKeepsLegacyVideoVariantForCompatibility(t *testing.T) {
	media := gjson.Parse(`[
		{
			"type": "video",
			"video_info": {"variants": [
				{"bitrate": 1280000, "url": "https://example.invalid/video.mp4"},
				{"url": "https://example.invalid/playlist.m3u8"}
			]}
		},
		{"type": "photo", "media_url_https": "https://example.invalid/photo.jpg"}
	]`)

	urls, legacyURLs := getUrlsFromMedia(&media)

	if got, want := len(urls), 2; got != want {
		t.Fatalf("URLs length = %d, want %d", got, want)
	}
	if got, want := len(legacyURLs), len(urls); got != want {
		t.Fatalf("legacy URLs length = %d, want %d", got, want)
	}
	if urls[0] != "https://example.invalid/video.mp4" {
		t.Fatalf("preferred video URL = %q", urls[0])
	}
	if legacyURLs[0] != "https://example.invalid/playlist.m3u8" {
		t.Fatalf("legacy video URL = %q", legacyURLs[0])
	}
	if legacyURLs[1] != urls[1] {
		t.Fatalf("photo legacy URL = %q, want %q", legacyURLs[1], urls[1])
	}
}

func TestMakeUrlMarshalsVariablesCleanly(t *testing.T) {
	u := makeUrl(&userByScreenName{screenName: `alice"test`})
	if len(u) == 0 {
		t.Fatal("makeUrl returned empty URL")
	}
	if got := (&userMedia{}).Path(); got != UserMediaPath() {
		t.Fatalf("userMedia.Path() = %q, want %q", got, UserMediaPath())
	}
}

func TestParseListWrapsErrResourceUnavailable(t *testing.T) {
	missing := gjson.Parse(`{}`).Get("data.list")
	_, err := parseList(&missing)
	if !errors.Is(err, ErrResourceUnavailable) {
		t.Fatalf("parseList(missing) error = %v, want errors.Is(_, ErrResourceUnavailable)", err)
	}
}

func TestExtractScreenNameFromHome(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{name: "escaped embedded json", body: `{\"core\":{\"name\":\"Leex\",\"screen_name\":\"V4268045\"}}`, want: "V4268045"},
		{name: "plain json", body: `{"screen_name":"alice"}`, want: "alice"},
		{name: "missing", body: `<html></html>`, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := extractScreenNameFromHome([]byte(tt.body)); got != tt.want {
				t.Fatalf("extractScreenNameFromHome() = %q, want %q", got, tt.want)
			}
		})
	}
}
