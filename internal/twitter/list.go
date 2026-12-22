package twitter

import (
	"context"
	"fmt"
	"html"

	"github.com/go-resty/resty/v2"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/unkmonster/tmd/internal/logging"
)

type ListBase interface {
	GetMembers(context.Context, *resty.Client) (*MembersResult, error)
	GetId() int64
	Title() string
}

type MembersResult struct {
	Users []*User
}

type List struct {
	Id          uint64
	MemberCount int
	Name        string
	Creator     *User
}

// GetLst 查询列表信息。列表是用户私有资源，只能使用主账号的身份凭据访问。
// 不使用多账号轮询（SelectClientMFQ），因为附加账号没有该列表的可见性。
func GetLst(ctx context.Context, client *resty.Client, id uint64) (*List, error) {
	api := listByRestId{}
	api.id = id
	url := makeUrl(&api)
	log.Debugf("[twitter] List request list_id=%d account=%s endpoint=%s", id, ClientNameForLog(client), endpointForLog(url))

	body, err := doSingleClientGet(ctx, client, url)
	if err != nil {
		log.Debugf("[twitter] List request failed list_id=%d account=%s error=%q", id, ClientNameForLog(client), logging.RedactError(err))
		return nil, err
	}

	list := gjson.GetBytes(body, "data.list")
	return parseList(&list)
}

func parseList(list *gjson.Result) (*List, error) {
	if !list.Exists() || !list.IsObject() {
		return nil, fmt.Errorf("%w: %w: the list doesn't exist", ErrListNotFound, ErrResourceUnavailable)
	}
	id_str := list.Get("id_str")
	member_count := list.Get("member_count")
	name := list.Get("name")

	result := List{}
	result.Id = id_str.Uint()
	if result.Id == 0 {
		return nil, fmt.Errorf("%w: %w: the list doesn't exist", ErrListNotFound, ErrResourceUnavailable)
	}
	result.MemberCount = int(member_count.Int())
	result.Name = html.UnescapeString(name.String())

	user_results := list.Get("user_results")
	if user_results.Exists() {
		if creator, _, err := parseUserResults(&user_results); err == nil {
			result.Creator = creator
		}
	}

	return &result, nil
}

func itemContentsToUsers(itemContents []gjson.Result) MembersResult {
	result := MembersResult{
		Users: make([]*User, 0, len(itemContents)),
	}
	for _, ic := range itemContents {
		user_results := ic.Get("user_results")
		if user_results.String() == "{}" {
			continue
		}
		u, _, err := parseUserResults(&user_results)
		if err != nil {
			log.Debugf("[twitter] User parse failed error=%q", logging.RedactError(err))
			continue
		}
		if u != nil {
			result.Users = append(result.Users, u)
		}
	}
	return result
}

func getMembers(ctx context.Context, client *resty.Client, api timelineApi, instsPath string) (*MembersResult, error) {
	api.SetCursor("")
	itemContents, err := getTimelineItemContentsTillEnd(ctx, api, client, instsPath)
	result := itemContentsToUsers(itemContents)
	if err != nil {
		return &result, err
	}
	return &result, nil
}

// GetMembers 获取列表成员。列表是用户私有资源，只能使用主账号的身份凭据访问。
// 不使用多账号轮询（SelectClientMFQ），因为附加账号没有该列表的可见性。
func (list *List) GetMembers(ctx context.Context, client *resty.Client) (*MembersResult, error) {
	api := listMembers{}
	api.count = 200
	api.id = list.Id
	return getMembers(ctx, client, &api, "data.list.members_timeline.timeline.instructions")
}

func (list *List) GetId() int64 {
	return int64(list.Id)
}

func (list *List) Title() string {
	return fmt.Sprintf("%s(%d)", list.Name, list.Id)
}

type UserFollowing struct {
	creator *User
}

func (fo UserFollowing) GetMembers(ctx context.Context, client *resty.Client) (*MembersResult, error) {
	api := following{}
	api.count = 200
	api.uid = fo.creator.Id
	return getMembers(ctx, client, &api, "data.user.result.timeline.timeline.instructions")
}

func (fo UserFollowing) GetId() int64 {
	return -int64(fo.creator.Id)
}

func (fo UserFollowing) Title() string {
	name := fmt.Sprintf("%s's Following", fo.creator.ScreenName)
	return name
}
