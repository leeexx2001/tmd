package twitter

import (
	"context"
	"fmt"

	log "github.com/sirupsen/logrus"

	"github.com/go-resty/resty/v2"
	"github.com/tidwall/gjson"
	"github.com/unkmonster/tmd/internal/logging"
)

func fallbackInstructionPath(path string) string {
	switch path {
	case "data.user.result.timeline_v2.timeline.instructions":
		return "data.user.result.timeline.timeline.instructions"
	case "data.user.result.timeline.timeline.instructions":
		return "data.user.result.timeline_v2.timeline.instructions"
	default:
		return ""
	}
}

func getInstructions(resp []byte, path string) (gjson.Result, error) {
	inst := gjson.GetBytes(resp, path)
	if !inst.Exists() || !inst.IsArray() {
		if alt := fallbackInstructionPath(path); alt != "" {
			if altInst := gjson.GetBytes(resp, alt); altInst.Exists() && altInst.IsArray() {
				inst = altInst
			}
		}
	}
	if !inst.Exists() || !inst.IsArray() {
		typeName := gjson.GetBytes(resp, "data.user.result.__typename").String()
		if typeName != "" && typeName != "User" {
			return gjson.Result{}, fmt.Errorf("user unavailable: __typename is %s", typeName)
		}
		// 简化错误信息，避免输出原始响应数据
		return gjson.Result{}, fmt.Errorf("%w: unable to get timeline data: the resource may not exist or be private", ErrResourceUnavailable)
	}
	return inst, nil
}

func getEntries(instructions gjson.Result) gjson.Result {
	for _, inst := range instructions.Array() {
		if inst.Get("type").String() == "TimelineAddEntries" {
			return inst.Get("entries")
		}
	}
	return gjson.Result{}
}

func getModuleItems(instructions gjson.Result) gjson.Result {
	for _, inst := range instructions.Array() {
		if inst.Get("type").String() == "TimelineAddToModule" {
			return inst.Get("moduleItems")
		}
	}
	return gjson.Result{}
}

func getNextCursorSafe(entries gjson.Result) string {
	if !entries.Exists() || !entries.IsArray() {
		return ""
	}
	array := entries.Array()
	for i := len(array) - 1; i >= 0; i-- {
		if array[i].Get("content.entryType").String() == "TimelineTimelineCursor" &&
			array[i].Get("content.cursorType").String() == "Bottom" {
			return array[i].Get("content.value").String()
		}
	}
	return ""
}

func getItemContentFromModuleItem(moduleItem gjson.Result) (gjson.Result, error) {
	res := moduleItem.Get("item.itemContent")
	if !res.Exists() {
		return gjson.Result{}, fmt.Errorf("invalid ModuleItem: %s", moduleItem.String())
	}
	return res, nil
}

func getItemContentsFromEntry(entry gjson.Result) ([]gjson.Result, error) {
	content := entry.Get("content")
	switch content.Get("entryType").String() {
	case "TimelineTimelineModule":
		return content.Get("items.#.item.itemContent").Array(), nil
	case "TimelineTimelineItem":
		return []gjson.Result{content.Get("itemContent")}, nil
	default:
		return nil, fmt.Errorf("invalid entry: %s", entry.String())
	}
}

func getTimelineResp(ctx context.Context, api timelineApi, client *resty.Client) ([]byte, error) {
	url := makeUrl(api)
	log.Debugf("[twitter] Timeline request endpoint=%s account=%s", endpointForLog(url), ClientNameForLog(client))
	body, err := doSingleClientGet(ctx, client, url)
	if err != nil {
		log.Debugf("[twitter] Timeline request failed endpoint=%s account=%s error=%q", endpointForLog(url), ClientNameForLog(client), logging.RedactError(err))
		return nil, err
	}
	return body, nil
}

// 获取时间线 API 并返回所有 itemContent 和 底部 cursor
func getTimelineItemContents(ctx context.Context, api timelineApi, client *resty.Client, instPath string) ([]gjson.Result, string, error) {
	resp, err := getTimelineResp(ctx, api, client)
	if err != nil {
		return nil, "", err
	}
	return parseTimelinePage(resp, instPath)
}

func getTimelineItemContentsMFQ(
	ctx context.Context,
	api timelineApi,
	master *resty.Client,
	additional []*resty.Client,
	user *User,
	instPath string,
	stickyClient **resty.Client,
) ([]gjson.Result, string, error) {
	rawURL := makeUrl(api)
	body, err := doMFQGet(ctx, master, additional, user, api.Path(), rawURL, stickyClient)
	if err != nil {
		return nil, "", err
	}
	return parseTimelinePage(body, instPath)
}

func parseTimelinePage(resp []byte, instPath string) ([]gjson.Result, string, error) {

	// is temporarily unavailable because it violates the Twitter Media Policy.
	// Protected User's following: Permission denied
	if string(resp) == "{\"data\":{\"user\":{}}}" {
		return nil, "", nil
	}
	instructions, err := getInstructions(resp, instPath)
	if err != nil {
		return nil, "", err
	}
	entries := getEntries(instructions)
	moduleItems := getModuleItems(instructions)
	if !entries.Exists() && !moduleItems.Exists() {
		return nil, "", nil
	}

	itemContents := make([]gjson.Result, 0)
	if entries.IsArray() {
		for _, entry := range entries.Array() {
			if entry.Get("content.entryType").String() != "TimelineTimelineCursor" {
				contents, err := getItemContentsFromEntry(entry)
				if err != nil {
					log.Debugf("[twitter] Timeline entry parse failed error=%q", logging.RedactError(err))
					continue
				}
				itemContents = append(itemContents, contents...)
			}
		}
	}
	if moduleItems.IsArray() {
		for _, moduleItem := range moduleItems.Array() {
			content, err := getItemContentFromModuleItem(moduleItem)
			if err != nil {
				log.Debugf("[twitter] Timeline module parse failed error=%q", logging.RedactError(err))
				continue
			}
			itemContents = append(itemContents, content)
		}
	}
	return itemContents, getNextCursorSafe(entries), nil
}

func getTimelineItemContentsTillEnd(ctx context.Context, api timelineApi, client *resty.Client, instPath string) ([]gjson.Result, error) {
	res := make([]gjson.Result, 0)
	seenCursors := make(map[string]struct{})

	for {
		page, next, err := getTimelineItemContents(ctx, api, client, instPath)
		if err != nil {
			return res, err
		}

		if len(page) == 0 {
			break // empty page
		}

		res = append(res, page...)
		if next == "" {
			break
		}
		if _, seen := seenCursors[next]; seen {
			break
		}
		seenCursors[next] = struct{}{}
		api.SetCursor(next)
	}

	return res, nil
}
