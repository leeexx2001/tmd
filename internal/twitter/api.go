package twitter

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
)

const HOST = "https://x.com"
const AvgTweetsPerPage = 70

const defaultTimelineFeatures = `{"rweb_tipjar_consumption_enabled":true,"responsive_web_graphql_exclude_directive_enabled":true,"verified_phone_label_enabled":false,"creator_subscriptions_tweet_preview_api_enabled":true,"responsive_web_graphql_timeline_navigation_enabled":true,"responsive_web_graphql_skip_user_profile_image_extensions_enabled":false,"communities_web_enable_tweet_community_results_fetch":true,"c9s_tweet_anatomy_moderator_badge_enabled":true,"articles_preview_enabled":true,"tweetypie_unmention_optimization_enabled":true,"responsive_web_edit_tweet_api_enabled":true,"graphql_is_translatable_rweb_tweet_is_translatable_enabled":true,"view_counts_everywhere_api_enabled":true,"longform_notetweets_consumption_enabled":true,"responsive_web_twitter_article_tweet_consumption_enabled":true,"tweet_awards_web_tipping_enabled":false,"creator_subscriptions_quote_tweet_preview_enabled":false,"freedom_of_speech_not_reach_fetch_enabled":true,"standardized_nudges_misinfo":true,"tweet_with_visibility_results_prefer_gql_limited_actions_policy_enabled":true,"rweb_video_timestamps_enabled":true,"longform_notetweets_rich_text_read_enabled":true,"longform_notetweets_inline_media_enabled":true,"responsive_web_enhance_cards_enabled":false}`

const (
	defaultUserByScreenNameQueryID = "xmU6X_CKVnQ5lSrCbAmJsg"
	defaultUserMediaQueryID        = "MOLbHrtk8Ovu7DUNOLcXiA"
	defaultListByRestIdQueryID     = "ZMQOSpxDo0cP5Cdt8MgEVA"
	defaultListMembersQueryID      = "3dQPyRyAj6Lslp4e0ClXzg"
	defaultFollowingQueryID        = "7FEKOPNAvxWASt6v9gfCXw"
)

var validQueryIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func resolveGraphQLPath(envKey, defaultQueryID, opName string) string {
	qid := strings.TrimSpace(os.Getenv(envKey))
	if qid == "" || !validQueryIDPattern.MatchString(qid) {
		qid = defaultQueryID
	}
	return fmt.Sprintf("/i/api/graphql/%s/%s", qid, opName)
}

// UserMediaPath returns the resolved GraphQL path for UserMedia so callers
// such as SelectClientMFQ and doMFQGet use the exact same rate-limit key as GetMediasWithPool.
func UserMediaPath() string {
	return (&userMedia{}).Path()
}

func mustMarshalJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

type api interface {
	Path() string
	QueryParam() url.Values
}

type timelineApi interface {
	SetCursor(cursor string)
	api
}

func makeUrl(api api) string {
	u, _ := url.Parse(HOST) // 这里绝对不会出错
	u = u.JoinPath(api.Path())
	u.RawQuery = api.QueryParam().Encode()
	return u.String()
}

type userByScreenName struct {
	screenName string
}

func (*userByScreenName) Path() string {
	return resolveGraphQLPath("TMD_GQL_USER_BY_SCREEN_NAME", defaultUserByScreenNameQueryID, "UserByScreenName")
}

func (a *userByScreenName) QueryParam() url.Values {
	v := url.Values{}

	variables := mustMarshalJSON(struct {
		ScreenName               string `json:"screen_name"`
		WithSafetyModeUserFields bool   `json:"withSafetyModeUserFields"`
	}{
		ScreenName:               a.screenName,
		WithSafetyModeUserFields: true,
	})
	features := `{"hidden_profile_subscriptions_enabled":true,"rweb_tipjar_consumption_enabled":true,"responsive_web_graphql_exclude_directive_enabled":true,"verified_phone_label_enabled":false,"subscriptions_verification_info_is_identity_verified_enabled":true,"subscriptions_verification_info_verified_since_enabled":true,"highlights_tweets_tab_ui_enabled":true,"responsive_web_twitter_article_notes_tab_enabled":true,"subscriptions_feature_can_gift_premium":false,"creator_subscriptions_tweet_preview_api_enabled":true,"responsive_web_graphql_skip_user_profile_image_extensions_enabled":false,"responsive_web_graphql_timeline_navigation_enabled":true}`
	fieldToggles := `{"withAuxiliaryUserLabels":false}`

	v.Set("variables", variables)
	v.Set("features", features)
	v.Set("fieldToggles", fieldToggles)
	return v
}

type userMedia struct {
	userId uint64
	count  int
	cursor string
}

func (*userMedia) Path() string {
	return resolveGraphQLPath("TMD_GQL_USER_MEDIA", defaultUserMediaQueryID, "UserMedia")
}

func (a *userMedia) QueryParam() url.Values {
	v := url.Values{}

	variables := mustMarshalJSON(struct {
		UserID                 string `json:"userId"`
		Count                  int    `json:"count"`
		Cursor                 string `json:"cursor"`
		IncludePromotedContent bool   `json:"includePromotedContent"`
		WithClientEventToken   bool   `json:"withClientEventToken"`
		WithBirdwatchNotes     bool   `json:"withBirdwatchNotes"`
		WithVoice              bool   `json:"withVoice"`
		WithV2Timeline         bool   `json:"withV2Timeline"`
	}{
		UserID:                 strconv.FormatUint(a.userId, 10),
		Count:                  a.count,
		Cursor:                 a.cursor,
		IncludePromotedContent: false,
		WithClientEventToken:   false,
		WithBirdwatchNotes:     false,
		WithVoice:              true,
		WithV2Timeline:         true,
	})
	features := defaultTimelineFeatures
	fieldToggles := `{"withArticlePlainText":false}`

	v.Set("variables", variables)
	v.Set("features", features)
	v.Set("fieldToggles", fieldToggles)
	return v
}

func (a *userMedia) SetCursor(cursor string) {
	a.cursor = cursor
}

type listByRestId struct {
	id uint64
}

func (*listByRestId) Path() string {
	return resolveGraphQLPath("TMD_GQL_LIST_BY_REST_ID", defaultListByRestIdQueryID, "ListByRestId")
}

func (a *listByRestId) QueryParam() url.Values {
	v := url.Values{}

	variables := mustMarshalJSON(struct {
		ListID string `json:"listId"`
	}{
		ListID: strconv.FormatUint(a.id, 10),
	})
	features := `{"rweb_tipjar_consumption_enabled":true,"responsive_web_graphql_exclude_directive_enabled":true,"verified_phone_label_enabled":false,"responsive_web_graphql_skip_user_profile_image_extensions_enabled":false,"responsive_web_graphql_timeline_navigation_enabled":true}`

	v.Set("variables", variables)
	v.Set("features", features)
	return v
}

type listMembers struct {
	id     uint64
	count  int
	cursor string
}

func (*listMembers) Path() string {
	return resolveGraphQLPath("TMD_GQL_LIST_MEMBERS", defaultListMembersQueryID, "ListMembers")
}

func (a *listMembers) QueryParam() url.Values {
	v := url.Values{}
	variables := mustMarshalJSON(struct {
		ListID                   string `json:"listId"`
		Count                    int    `json:"count"`
		WithSafetyModeUserFields bool   `json:"withSafetyModeUserFields"`
		Cursor                   string `json:"cursor"`
	}{
		ListID:                   strconv.FormatUint(a.id, 10),
		Count:                    a.count,
		WithSafetyModeUserFields: true,
		Cursor:                   a.cursor,
	})
	features := defaultTimelineFeatures

	v.Set("variables", variables)
	v.Set("features", features)
	return v
}

func (a *listMembers) SetCursor(cursor string) {
	a.cursor = cursor
}

type following struct {
	uid    uint64
	count  int
	cursor string
}

func (*following) Path() string {
	return resolveGraphQLPath("TMD_GQL_FOLLOWING", defaultFollowingQueryID, "Following")
}

func (a *following) QueryParam() url.Values {
	v := url.Values{}
	variables := mustMarshalJSON(struct {
		UserID                 string `json:"userId"`
		Count                  int    `json:"count"`
		IncludePromotedContent bool   `json:"includePromotedContent"`
		Cursor                 string `json:"cursor"`
	}{
		UserID:                 strconv.FormatUint(a.uid, 10),
		Count:                  a.count,
		IncludePromotedContent: false,
		Cursor:                 a.cursor,
	})
	features := defaultTimelineFeatures

	v.Set("variables", variables)
	v.Set("features", features)
	return v
}

func (a *following) SetCursor(cursor string) {
	a.cursor = cursor
}
