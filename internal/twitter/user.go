package twitter

import (
	"context"
	"fmt"
	"html"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/go-resty/resty/v2"
	"github.com/tidwall/gjson"
	"github.com/unkmonster/tmd/internal/logging"
	"github.com/unkmonster/tmd/internal/utils"
)

type FollowState int

const (
	FS_UNFOLLOW FollowState = iota
	FS_FOLLOWING
	FS_REQUESTED
)

type User struct {
	Id           uint64
	Name         string
	ScreenName   string
	IsProtected  bool
	FriendsCount int
	Followstate  FollowState
	MediaCount   int
	Muting       bool
	Blocking     bool
	AvatarURL    string // 头像URL
	BannerURL    string // 横幅URL
	Description  string // 用户简介
	Location     string // 位置
	URL          string // 个人链接
	Verified     bool   // 是否认证
	CreatedAt    string // 账号创建时间
}

func GetUserByScreenName(ctx context.Context, master *resty.Client, additional []*resty.Client, screenName string) (*User, uint64, error) {
	cleanName := strings.TrimPrefix(strings.TrimSpace(screenName), "@")
	api := &userByScreenName{screenName: cleanName}
	u := makeUrl(api)
	var sticky *resty.Client
	body, err := doMFQGet(ctx, master, additional, nil, api.Path(), u, &sticky)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to get user [%s]: %w", cleanName, err)
	}
	r, uid, err := parseUserFromBody(body)
	if err != nil {
		// 注意：通过 screen_name 查询时，UserUnavailable 响应不包含 rest_id
		// 所以 uid 可能为 0，调用方需要检查
		return nil, uid, fmt.Errorf("failed to get user [%s]: %w", cleanName, err)
	}
	// following/muting/blocking 等关系字段随查询账号变化。附加账号只用于分担查询压力，
	// 受保护账号能否下载、是否忽略用户必须以主账号视角为准，因此用主账号重新确认。
	if sticky != master && userRelationshipNeedsMaster(r) {
		body, err = doSingleClientGet(ctx, master, u)
		if err != nil {
			return nil, uid, fmt.Errorf("failed to get user [%s] via master account: %w", cleanName, err)
		}
		r, uid, err = parseUserFromBody(body)
		if err != nil {
			return nil, uid, fmt.Errorf("failed to get user [%s] via master account: %w", cleanName, err)
		}
	}
	return r, uid, nil
}

// userRelationshipNeedsMaster 判断附加账号返回的关系字段是否会改变主账号语义下的决策
// （受保护账号的可见性/自动关注、静音/屏蔽忽略）。
func userRelationshipNeedsMaster(u *User) bool {
	return u.IsProtected || u.Muting || u.Blocking
}

func parseUserFromBody(body []byte) (*User, uint64, error) {
	user := gjson.GetBytes(body, "data.user")
	if !user.Exists() {
		return nil, 0, fmt.Errorf("%w: user does not exist or is not accessible", ErrUserUnavailable)
	}
	return parseUserResults(&user)
}

func parseUserResults(user_results *gjson.Result) (*User, uint64, error) {
	result := user_results.Get("result")
	if !result.Exists() {
		return nil, 0, fmt.Errorf("%w: user result does not exist", ErrUserUnavailable)
	}
	if result.Get("__typename").String() == "UserUnavailable" {
		// 返回不可访问用户的 ID，用于标记状态
		if restId := result.Get("rest_id"); restId.Exists() {
			log.Debugf("[twitter] User unavailable rest_id=%s", restId.String())
			return nil, restId.Uint(), fmt.Errorf("%w: user unavaiable", ErrUserUnavailable)
		}
		// 尝试从其他字段获取ID
		log.Debugf("[twitter] User unavailable rest_id=unknown")
		return nil, 0, fmt.Errorf("%w: user unavaiable", ErrUserUnavailable)
	}
	legacy := result.Get("legacy")
	core := result.Get("core")
	rel := result.Get("relationship_perspectives")

	restId := result.Get("rest_id")
	friends_count := legacy.Get("friends_count")

	name := core.Get("name")
	if !name.Exists() || name.String() == "" {
		name = legacy.Get("name")
	}
	screen_name := core.Get("screen_name")
	if !screen_name.Exists() || screen_name.String() == "" {
		screen_name = legacy.Get("screen_name")
	}

	isBool := func(r gjson.Result) bool {
		return r.Type == gjson.True || r.Type == gjson.False
	}

	protected := false
	if p := result.Get("privacy.protected"); isBool(p) {
		protected = p.Bool()
	} else if p := legacy.Get("protected"); isBool(p) {
		protected = p.Bool()
	}

	media_count := legacy.Get("media_count")

	muting := rel.Get("muting")
	if !isBool(muting) {
		muting = legacy.Get("muting")
	}
	blocking := rel.Get("blocking")
	if !isBool(blocking) {
		blocking = legacy.Get("blocking")
	}

	usr := User{}
	followingVal := false
	if foll := rel.Get("following"); isBool(foll) {
		followingVal = foll.Bool()
	} else if foll := legacy.Get("following"); isBool(foll) {
		followingVal = foll.Bool()
	}
	if followingVal {
		usr.Followstate = FS_FOLLOWING
	} else if rel.Get("follow_request_sent").Bool() || legacy.Get("follow_request_sent").Bool() {
		usr.Followstate = FS_REQUESTED
	} else {
		usr.Followstate = FS_UNFOLLOW
	}

	usr.FriendsCount = int(friends_count.Int())
	usr.Id = restId.Uint()
	usr.IsProtected = protected
	usr.Name = html.UnescapeString(name.String())
	usr.ScreenName = screen_name.String()
	usr.MediaCount = int(media_count.Int())
	usr.Muting = muting.Exists() && muting.Bool()
	usr.Blocking = blocking.Exists() && blocking.Bool()

	// 从API响应中提取头像和横幅URL
	if avatar := result.Get("avatar.image_url"); avatar.Exists() && avatar.String() != "" {
		usr.AvatarURL = avatar.String()
	} else if avatar := legacy.Get("profile_image_url_https"); avatar.Exists() && avatar.String() != "" {
		usr.AvatarURL = avatar.String()
	} else if avatar := legacy.Get("profile_image_url"); avatar.Exists() && avatar.String() != "" {
		usr.AvatarURL = avatar.String()
	}

	if banner := legacy.Get("profile_banner_url"); banner.Exists() {
		usr.BannerURL = banner.String()
	}

	// 提取用户简介和其他信息
	if desc := legacy.Get("description"); desc.Exists() {
		usr.Description = html.UnescapeString(desc.String())
	}
	if loc := result.Get("location.location"); loc.Exists() && loc.String() != "" {
		usr.Location = html.UnescapeString(loc.String())
	} else if loc := legacy.Get("location"); loc.Exists() {
		usr.Location = html.UnescapeString(loc.String())
	}
	if url := legacy.Get("url"); url.Exists() {
		usr.URL = url.String()
	}
	usr.Verified = legacy.Get("verified").Bool() || result.Get("is_blue_verified").Bool()
	if created := core.Get("created_at"); created.Exists() && created.String() != "" {
		usr.CreatedAt = created.String()
	} else if created := legacy.Get("created_at"); created.Exists() {
		usr.CreatedAt = created.String()
	}

	return &usr, usr.Id, nil
}

func (u *User) IsVisiable() bool {
	return u.Followstate == FS_FOLLOWING || !u.IsProtected
}

func itemContentsToTweets(itemContents []gjson.Result) []*Tweet {
	res := make([]*Tweet, 0, len(itemContents))
	for _, itemContent := range itemContents {
		tweetResults := itemContent.Get("tweet_results")
		tw, err := parseTweetResults(&tweetResults)
		if err != nil {
			log.Debugf("[twitter] Tweet parse failed error=%q", logging.RedactError(err))
			continue
		}
		if tw != nil {
			res = append(res, tw)
		}
	}
	return res
}

// 在逆序切片中，筛选出在 timerange 范围内的推文
func filterTweetsByTimeRange(tweets []*Tweet, min *time.Time, max *time.Time) (cutMin bool, cutMax bool, res []*Tweet) {
	n := len(tweets)
	begin, end := 0, n

	// 从左到右查找第一个小于 min 的推文
	if min != nil && !min.IsZero() {
		for i := 0; i < n; i++ {
			if !tweets[i].CreatedAt.After(*min) {
				end = i // 找到第一个不大于 min 的推文位置
				cutMin = true
				break
			}
		}
	}

	// 从右到左查找最后一个大于 max 的推文
	if max != nil && !max.IsZero() {
		for i := n - 1; i >= 0; i-- {
			if !tweets[i].CreatedAt.Before(*max) {
				begin = i + 1 // 找到第一个不小于 max 的推文位置
				cutMax = true
				break
			}
		}
	}

	if begin >= end {
		// 如果最终的范围无效，返回空结果
		return cutMin, cutMax, nil
	}

	res = tweets[begin:end]
	return
}

func (u *User) GetMedias(ctx context.Context, client *resty.Client, timeRange *utils.TimeRange) ([]*Tweet, error) {
	return u.GetMediasWithPool(ctx, client, nil, timeRange)
}

// GetMediasWithPool 分页拉取用户媒体推文；单页失败时自动切换可用账号或等待冷却后原地重试，不丢失已拉取页。
func (u *User) GetMediasWithPool(ctx context.Context, master *resty.Client, additional []*resty.Client, timeRange *utils.TimeRange) ([]*Tweet, error) {
	if !u.IsVisiable() {
		return nil, nil
	}

	api := userMedia{}
	api.count = 100
	api.cursor = ""
	api.userId = u.Id

	results := make([]*Tweet, 0)

	var minTime *time.Time
	var maxTime *time.Time

	if timeRange != nil {
		minTime = &timeRange.Min
		maxTime = &timeRange.Max
	}

	log.Debugf("[twitter] UserMedia start user=%s timerange=%t", u.ScreenName, timeRange != nil)

	var sticky *resty.Client
	seenCursors := make(map[string]struct{})
	for {
		itemContents, next, err := getTimelineItemContentsMFQ(
			ctx,
			&api,
			master,
			additional,
			u,
			"data.user.result.timeline_v2.timeline.instructions",
			&sticky,
		)
		if err != nil {
			log.Debugf("[twitter] UserMedia page failed user=%s account=%s error=%q", u.ScreenName, ClientNameForLog(sticky), logging.RedactError(err))
			return results, err
		}

		currentTweets := itemContentsToTweets(itemContents)
		if len(currentTweets) == 0 {
			break // empty page
		}

		stopAfterPage := false
		if next == "" {
			stopAfterPage = true
		} else if _, seen := seenCursors[next]; seen {
			stopAfterPage = true
		} else {
			seenCursors[next] = struct{}{}
			api.SetCursor(next)
		}

		if timeRange == nil {
			results = append(results, currentTweets...)
			if stopAfterPage {
				break
			}
			continue
		}

		// 筛选推文，并判断是否获取下页
		cutMin, cutMax, currentTweets := filterTweetsByTimeRange(currentTweets, minTime, maxTime)
		results = append(results, currentTweets...)

		if cutMin || stopAfterPage {
			break
		}
		if cutMax && len(currentTweets) != 0 {
			maxTime = nil
		}
	}
	return results, nil
}

func (u *User) Title() string {
	return fmt.Sprintf("%s(%s)", u.Name, u.ScreenName)
}

func (u *User) Following() UserFollowing {
	return UserFollowing{u}
}

func FollowUser(ctx context.Context, client *resty.Client, user *User) error {
	if client == nil {
		return ErrNoAvailableClient
	}
	rawURL := "https://x.com/i/api/1.1/friendships/create.json"
	endpointPath := endpointPathFromURL(rawURL)
	backoff := fetchRetryBaseBackoff
	transientAttempts := 0

	for ctx.Err() == nil {
		if err := waitClientReady(ctx, client, endpointPath); err != nil {
			return err
		}
		resp, err := client.R().SetFormData(map[string]string{
			"user_id": fmt.Sprintf("%d", user.Id),
		}).SetContext(ctx).Post(rawURL)
		if err == nil {
			err = validateGraphQLResponse(client, resp)
		}
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if GetClientError(client) != nil || !IsRetryableAPIError(err) {
			return err
		}
		if isCloudflareRateLimitError(err) {
			transientAttempts = 0
			continue
		}
		if clientCooldownRemaining(client) > 0 || rateLimitWaitDuration(client, endpointPath) > 0 {
			// 冷却/限流有明确恢复时间，等待后继续，不计入瞬时失败上限。
			transientAttempts = 0
			continue
		}
		transientAttempts++
		if fetchMaxTransientAttempts > 0 && transientAttempts >= fetchMaxTransientAttempts {
			log.Warnf("[twitter] Follow request retry exhausted user=@%s attempts=%d error=%q",
				user.ScreenName, transientAttempts, logging.RedactError(err))
			return err
		}
		if sleepErr := sleepContext(ctx, backoff); sleepErr != nil {
			return sleepErr
		}
		backoff = min(backoff*2, fetchRetryMaxBackoff)
	}
	return ctx.Err()
}
