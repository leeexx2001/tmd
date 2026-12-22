package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/unkmonster/tmd/internal/database"
)

// ============ ID 路径参数解析 ============

// resolvePathID 从路径参数中解析 uint64 ID，解析失败时自动写入 400 响应。
// 返回 true 表示成功，false 表示已写入错误响应。
// 注意：返回 uint64，调用 GetUserEntity(id int)/GetUserLinkById(id int32) 等函数时需显式转换。
func (s *Server) resolvePathID(w http.ResponseWriter, r *http.Request, paramName, resourceName string) (uint64, bool) {
	id, err := strconv.ParseUint(r.PathValue(paramName), 10, 64)
	if err != nil {
		log.Debugf("[db] Invalid path id resource=%s param=%s value=%q error=%q", resourceName, paramName, r.PathValue(paramName), err.Error())
		s.writeError(w, http.StatusBadRequest, "Invalid "+resourceName+" ID")
		return 0, false
	}
	return id, true
}

// ============ JSON 请求体解析 ============

// JSON 请求体大小上限：普通 JSON（配置、Cookie、调度条目、下载任务参数）
// 统一 1MB——足够承载真实负载，同时防止恶意/误操作大 body 撑爆内存。
// 上传接口（multipart 文件）与批量任务使用各自更大的显式上限。
const defaultJSONBodyLimit = 1 << 20

// rawContentBodyLimit 用于携带 raw YAML/批量内容字段的请求（conf.yaml、
// schedules.yaml、cookies YAML、批量任务列表）：内容本身可能较大，但仍
// 必须有界，防止无限写入磁盘。
const rawContentBodyLimit = 16 << 20

// limitJSONBody 为直接 json.NewDecoder 解码的 handler 套上统一大小上限，
// 返回的 error 可通过 writeBodyTooLarge 判断是否为超限。
func (s *Server) limitJSONBody(w http.ResponseWriter, r *http.Request, limit int64) {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
}

// writeBodyTooLarge 在解码错误为超限时写入 413 并返回 true。
func (s *Server) writeBodyTooLarge(w http.ResponseWriter, err error) bool {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		s.writeError(w, http.StatusRequestEntityTooLarge, "Request body too large")
		return true
	}
	return false
}

// decodeBody 解析 JSON 请求体，解析失败或超限时自动写入错误响应。
// 超限返回 413，与上传接口的 MaxBytesReader 语义一致。
func (s *Server) decodeBody(w http.ResponseWriter, r *http.Request, dest interface{}) bool {
	return s.decodeBodyWithLimit(w, r, defaultJSONBodyLimit, "api", false, dest)
}

func (s *Server) decodeBodyWithLimit(w http.ResponseWriter, r *http.Request, limit int64, logTag string, includeDetail bool, dest interface{}) bool {
	s.limitJSONBody(w, r, limit)
	if err := json.NewDecoder(r.Body).Decode(dest); err != nil {
		if s.writeBodyTooLarge(w, err) {
			return false
		}
		log.Debugf("[%s] Invalid request body path=%q error=%q", logTag, r.URL.Path, err.Error())
		if includeDetail {
			s.writeErrorDetail(w, http.StatusBadRequest, "Invalid request body", err.Error())
		} else {
			s.writeError(w, http.StatusBadRequest, "Invalid request body")
		}
		return false
	}
	return true
}

// ============ 泛型资源存在性检查 ============

// requireResource 检查资源是否找到，数据库错误或不存在时写入错误响应。
// 由于 Go 不支持方法级别的泛型参数，此函数为独立包级函数，
// 通过 writeError 回调将错误写入响应。
// writeError 需要绑定 http.ResponseWriter，推荐调用方式：
//
//	if !requireResource(w, user, err, "User", func(c int, m string) { s.writeError(w, c, m) }) {
//	    return
//	}
func requireResource[T any](resource *T, err error, resourceName string, writeError func(int, string)) bool {
	if err != nil {
		log.Errorf("[db] Resource load failed resource=%s error=%q", resourceName, err.Error())
		writeError(http.StatusInternalServerError, "Failed to get "+resourceName)
		return false
	}
	if resource == nil {
		writeError(http.StatusNotFound, resourceName+" not found")
		return false
	}
	return true
}

// ============ 统一响应写入 ============

// writeResourceJSON 写入资源操作成功响应（200 + 资源数据）
func (s *Server) writeResourceJSON(w http.ResponseWriter, item interface{}) {
	s.writeJSON(w, http.StatusOK, NewSuccessResponse(item))
}

// writeResourceDeleted 写入删除成功响应
func (s *Server) writeResourceDeleted(w http.ResponseWriter, resourceName string) {
	s.writeJSON(w, http.StatusOK, NewSuccessResponse(map[string]string{
		"message": resourceName + " deleted successfully",
	}))
}

// ============ 安全 COUNT 查询 ============
func (s *Server) countWithError(w http.ResponseWriter, table string, where string, args []interface{}) (int, bool) {
	total, err := database.Count(s.db, table, &database.QueryOptions{Where: where, Args: args})
	if err != nil {
		log.Errorf("[db] Count failed table=%s error=%q", table, err.Error())
		s.writeError(w, http.StatusInternalServerError, "Failed to query database")
		return 0, false
	}
	return total, true
}

// ============ 数据库操作错误响应 ============

// dbWriteError 统一记录数据库操作错误并写入 500 响应。
// op 用于日志标识具体操作（如 "UpdateUser"、"DelUser"），便于排查；
// 响应消息使用 "Database operation failed"（涵盖 Query/Update/Delete 等所有操作，语义一致）。
func (s *Server) dbWriteError(w http.ResponseWriter, err error, op string) {
	log.Errorf("[db] Operation failed op=%s error=%q", op, err.Error())
	s.writeError(w, http.StatusInternalServerError, "Database operation failed")
}

// writeResourceUpdateError 把"读取后记录已被并发删除"的哨兵映射为 404，其余仍按数据库错误返回 500。
func (s *Server) writeResourceUpdateError(w http.ResponseWriter, err error, resource, operation string) {
	switch {
	case errors.Is(err, database.ErrUserNotFound),
		errors.Is(err, database.ErrLstNotFound),
		errors.Is(err, database.ErrUserLinkNotFound):
		s.writeError(w, http.StatusNotFound, resource+" not found")
	default:
		s.dbWriteError(w, err, operation)
	}
}

// ============ 关联名称查询辅助 ============

// getListName 获取指定 List ID 的名称，查询失败或资源不存在时返回空字符串。
// 用于在返回 List Entity 等关联资源时填充外键（lst_id）的显示名称。
// 保持与原内联逻辑一致的外部行为：错误不向上抛出，仅记录警告日志便于排查。
func (s *Server) getListName(lstID uint64) string {
	lst, err := database.GetLst(s.db, lstID)
	if err != nil {
		log.Warnf("[db] Related name lookup failed resource=list id=%d error=%q", lstID, err.Error())
		return ""
	}
	if lst == nil {
		return ""
	}
	return lst.Name
}

// getListEntityName 获取指定 List Entity ID 的名称，查询失败或资源不存在时返回空字符串。
// 用于在返回 User Link 等关联资源时填充外键（parent_lst_entity_id）的显示名称。
// 保持与原内联逻辑一致的外部行为：错误不向上抛出，仅记录警告日志便于排查。
func (s *Server) getListEntityName(entityID int) string {
	entity, err := database.GetLstEntity(s.db, entityID)
	if err != nil {
		log.Warnf("[db] Related name lookup failed resource=list_entity id=%d error=%q", entityID, err.Error())
		return ""
	}
	if entity == nil {
		return ""
	}
	return entity.Name
}

// ============ Entity → Item 转换函数 ============

func dbUserToItem(u *database.User) DBUserItem {
	return DBUserItem{
		ID:           strconv.FormatUint(u.Id, 10),
		ScreenName:   u.ScreenName,
		Name:         u.Name,
		IsProtected:  u.IsProtected,
		FriendsCount: u.FriendsCount,
		IsAccessible: u.IsAccessible,
	}
}

func dbListToItem(l *database.Lst) DBListItem {
	return DBListItem{
		ID:      strconv.FormatUint(l.Id, 10),
		Name:    l.Name,
		OwnerID: strconv.FormatUint(l.OwnerUserId, 10),
	}
}

func dbEntityToItem(e *database.UserEntity) DBEntityItem {
	item := DBEntityItem{
		ID:         strconv.FormatInt(int64(database.NullInt32(e.Id)), 10),
		UserID:     strconv.FormatUint(e.UserId, 10),
		Name:       e.Name,
		ParentDir:  e.ParentDir,
		MediaCount: database.NullInt32(e.MediaCount),
	}
	if e.LatestReleaseTime.Valid {
		item.LatestReleaseTime = e.LatestReleaseTime.Time.UTC().Format(time.RFC3339)
	}
	return item
}

func dbLstEntityToItem(e *database.LstEntity, lstName string) DBListEntityItem {
	return DBListEntityItem{
		ID:        strconv.FormatInt(int64(database.NullInt32(e.Id)), 10),
		LstID:     strconv.FormatInt(e.LstId, 10),
		Name:      e.Name,
		ParentDir: e.ParentDir,
		ListName:  lstName,
	}
}

func dbUserLinkToItem(l *database.UserLink, lstEntName string) DBUserLinkItem {
	return DBUserLinkItem{
		ID:                  strconv.Itoa(int(l.Id)),
		UserID:              strconv.FormatUint(l.UserId, 10),
		Name:                l.Name,
		ParentLstEntityID:   strconv.Itoa(int(l.ParentLstEntityId)),
		ParentLstEntityName: lstEntName,
	}
}

func dbPrevNameToItem(n *database.UserPreviousNameWithCurrent) DBUserPreviousNameItem {
	return DBUserPreviousNameItem{
		ID:                strconv.Itoa(int(n.Id)),
		UserID:            strconv.FormatUint(n.UserId, 10),
		ScreenName:        n.ScreenName,
		Name:              n.Name,
		RecordDate:        n.RecordDate.Format("2006-01-02"),
		CurrentScreenName: n.CurrentScreenName,
		CurrentName:       n.CurrentName,
	}
}
