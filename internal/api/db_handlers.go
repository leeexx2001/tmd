package api

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/unkmonster/tmd/internal/database"
	entitypkg "github.com/unkmonster/tmd/internal/entity"
	"github.com/unkmonster/tmd/internal/logging"
	"github.com/unkmonster/tmd/internal/utils"
)

// ============ 排序字段白名单 ============

var userSortFields = map[string]string{
	"id":            "id",
	"screen_name":   "screen_name",
	"name":          "name",
	"friends_count": "friends_count",
	"is_accessible": "is_accessible",
}

var listSortFields = map[string]string{
	"id":       "id",
	"name":     "name",
	"owner_id": "owner_user_id",
}

var entitySortFields = map[string]string{
	"id":                  "id",
	"user_id":             "user_id",
	"name":                "name",
	"media_count":         "media_count",
	"latest_release_time": "latest_release_time",
}

var lstEntitySortFields = map[string]string{
	"id":     "id",
	"lst_id": "lst_id",
	"name":   "name",
}

var linkSortFields = map[string]string{
	"id":                   "id",
	"user_id":              "user_id",
	"name":                 "name",
	"parent_lst_entity_id": "parent_lst_entity_id",
}

var prevNameSortFields = map[string]string{
	"id":                  "pn.id",
	"user_id":             "pn.user_id",
	"screen_name":         "pn.screen_name",
	"name":                "pn.name",
	"record_date":         "pn.record_date",
	"current_screen_name": "u.screen_name",
}

func optionalUint64Query(r *http.Request, name string) (uint64, bool, error) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return 0, false, nil
	}
	value, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("invalid %s", name)
	}
	return value, true, nil
}

func logDBInvalidInput(field, value string, err error) {
	if err == nil {
		log.Debugf("[db] Invalid input field=%s value=%q", field, value)
		return
	}
	log.Debugf("[db] Invalid input field=%s value=%q error=%q", field, value, err.Error())
}

// ============ Users 管理 ============

func (s *Server) handleDBUsers(w http.ResponseWriter, r *http.Request) {
	pagination := NewPagination(r)

	var whereConditions []string
	var args []interface{}

	// 搜索关键词
	if keyword := r.URL.Query().Get("q"); keyword != "" {
		cond, searchArgs := database.BuildSearchCondition(
			[]string{"screen_name", "name"},
			keyword,
		)
		whereConditions = append(whereConditions, cond)
		args = append(args, searchArgs...)
	}

	// 可访问状态筛选
	if accessible := r.URL.Query().Get("accessible"); accessible != "" {
		whereConditions = append(whereConditions, "is_accessible = ?")
		args = append(args, accessible == "true")
	}

	// 保护状态筛选
	if protected := r.URL.Query().Get("protected"); protected != "" {
		whereConditions = append(whereConditions, "protected = ?")
		args = append(args, protected == "true")
	}

	whereClause := strings.Join(whereConditions, " AND ")

	total, ok := s.countWithError(w, "users", whereClause, args)
	if !ok {
		return
	}

	orderBy := pagination.BuildOrderBy(userSortFields)
	users, err := database.QueryUsers(s.db, whereClause, args, orderBy, pagination.PageSize, pagination.Offset)
	if err != nil {
		s.dbWriteError(w, err, "QueryUsers")
		return
	}

	items := make([]DBUserItem, len(users))
	for i, u := range users {
		items[i] = dbUserToItem(&u)
	}

	s.writeJSON(w, http.StatusOK, NewSuccessResponse(pagination.ToResponse(items, total)))
}

func (s *Server) handleDBUserDetail(w http.ResponseWriter, r *http.Request) {
	id, ok := s.resolvePathID(w, r, "id", "user")
	if !ok {
		return
	}

	user, err := database.GetUserById(s.db, id)
	if !requireResource(user, err, "User", func(c int, m string) { s.writeError(w, c, m) }) {
		return
	}

	s.writeResourceJSON(w, dbUserToItem(user))
}

func (s *Server) handleDBUserUpdate(w http.ResponseWriter, r *http.Request) {
	id, ok := s.resolvePathID(w, r, "id", "user")
	if !ok {
		return
	}

	var req struct {
		ScreenName   *string `json:"screen_name,omitempty"`
		Name         *string `json:"name,omitempty"`
		FriendsCount *int    `json:"friends_count,omitempty"`
		IsProtected  *bool   `json:"protected,omitempty"`
		IsAccessible *bool   `json:"is_accessible,omitempty"`
	}

	if !s.decodeBody(w, r, &req) {
		return
	}

	user, err := database.GetUserById(s.db, id)
	if !requireResource(user, err, "User", func(c int, m string) { s.writeError(w, c, m) }) {
		return
	}
	changes := make(map[string]interface{}, 5)
	if req.ScreenName != nil {
		if err := validateScreenName(*req.ScreenName); err != nil {
			logDBInvalidInput("screen_name", *req.ScreenName, err)
			s.writeErrorDetail(w, http.StatusBadRequest, "Invalid screen name", err.Error())
			return
		}
		user.ScreenName = *req.ScreenName
		changes["screen_name"] = *req.ScreenName
	}
	if req.Name != nil {
		if err := validateFieldName(*req.Name); err != nil {
			logDBInvalidInput("name", *req.Name, err)
			s.writeErrorDetail(w, http.StatusBadRequest, "Invalid name", err.Error())
			return
		}
		user.Name = *req.Name
		changes["name"] = *req.Name
	}
	if req.FriendsCount != nil {
		user.FriendsCount = *req.FriendsCount
		changes["friends_count"] = *req.FriendsCount
	}
	if req.IsProtected != nil {
		user.IsProtected = *req.IsProtected
		changes["protected"] = *req.IsProtected
	}
	if req.IsAccessible != nil {
		user.IsAccessible = *req.IsAccessible
		changes["is_accessible"] = *req.IsAccessible
	}
	// 只写显式提供的列：整行写回会与下载中的 SyncUser 并发互相覆盖。
	if err := database.UpdateUserFields(s.db, id, changes); err != nil {
		s.writeResourceUpdateError(w, err, "User", "UpdateUser")
		return
	}

	s.writeResourceJSON(w, dbUserToItem(user))
}

func (s *Server) handleDBUserDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := s.resolvePathID(w, r, "id", "user")
	if !ok {
		return
	}

	user, err := database.GetUserById(s.db, id)
	if !requireResource(user, err, "User", func(c int, m string) { s.writeError(w, c, m) }) {
		return
	}

	cascade, err := database.CountUserCascade(s.db, id)
	if err != nil {
		s.dbWriteError(w, err, "CountUserCascade")
		return
	}

	// 链接文件在列表目录里，只删 user_links 行会留下无法追踪的孤儿链接。
	// 先把链接文件改名暂存；任一文件被占用/无权限时整体回滚并中止，避免删掉实体后才发现失败。
	stagedLinks, err := s.stageUserLinkRemovals(id)
	if err != nil {
		s.writeEntityMutationError(w, err, "User link", "", "RemoveUserLinkFiles")
		return
	}

	// 再按实体生命周期（staged removal + journal）删除用户实体目录，
	// 最后删用户行；否则 DelUser 直删行会留下无 journal 的孤儿媒体目录。
	if err := entitypkg.RemoveAllUserEntities(s.db, id); err != nil {
		rollbackStagedLinkRemovals(stagedLinks)
		s.writeEntityMutationError(w, err, "Entity", "Entity directory already exists", "RemoveUserEntity")
		return
	}

	if err := database.DelUser(s.db, id); err != nil {
		rollbackStagedLinkRemovals(stagedLinks)
		s.dbWriteError(w, err, "DelUser")
		return
	}
	commitStagedLinkRemovals(stagedLinks)

	s.writeJSON(w, http.StatusOK, NewSuccessResponse(map[string]interface{}{
		"message":                "User deleted successfully",
		"cascade_links":          cascade.LinkCount,
		"cascade_entities":       cascade.EntityCount,
		"cascade_previous_names": cascade.NameCount,
	}))
}

// ============ Lists 管理 ============

func (s *Server) handleDBLists(w http.ResponseWriter, r *http.Request) {
	pagination := NewPagination(r)

	var whereConditions []string
	var args []interface{}

	if keyword := r.URL.Query().Get("q"); keyword != "" {
		cond, searchArgs := database.BuildSearchCondition([]string{"name"}, keyword)
		whereConditions = append(whereConditions, cond)
		args = append(args, searchArgs...)
	}

	ownerUID, hasOwnerID, err := optionalUint64Query(r, "ownerId")
	if err != nil {
		logDBInvalidInput("ownerId", r.URL.Query().Get("ownerId"), err)
		s.writeError(w, http.StatusBadRequest, "Invalid owner ID")
		return
	}
	if hasOwnerID {
		whereConditions = append(whereConditions, "owner_user_id = ?")
		args = append(args, ownerUID)
	}

	whereClause := strings.Join(whereConditions, " AND ")

	total, ok := s.countWithError(w, "lsts", whereClause, args)
	if !ok {
		return
	}

	orderBy := pagination.BuildOrderBy(listSortFields)
	lists, err := database.QueryLists(s.db, whereClause, args, orderBy, pagination.PageSize, pagination.Offset)
	if err != nil {
		s.dbWriteError(w, err, "QueryLists")
		return
	}

	items := make([]DBListItem, len(lists))
	for i, l := range lists {
		items[i] = dbListToItem(&l)
	}

	s.writeJSON(w, http.StatusOK, NewSuccessResponse(pagination.ToResponse(items, total)))
}

func (s *Server) handleDBListDetail(w http.ResponseWriter, r *http.Request) {
	id, ok := s.resolvePathID(w, r, "id", "list")
	if !ok {
		return
	}

	lst, err := database.GetLst(s.db, id)
	if !requireResource(lst, err, "List", func(c int, m string) { s.writeError(w, c, m) }) {
		return
	}

	s.writeResourceJSON(w, dbListToItem(lst))
}

func (s *Server) handleDBListUpdate(w http.ResponseWriter, r *http.Request) {
	id, ok := s.resolvePathID(w, r, "id", "list")
	if !ok {
		return
	}

	var req struct {
		Name    *string `json:"name,omitempty"`
		OwnerID *string `json:"owner_user_id,omitempty"`
	}

	if !s.decodeBody(w, r, &req) {
		return
	}

	lst, err := database.GetLst(s.db, id)
	if !requireResource(lst, err, "List", func(c int, m string) { s.writeError(w, c, m) }) {
		return
	}

	if req.Name != nil {
		if err := validateFieldName(*req.Name); err != nil {
			logDBInvalidInput("name", *req.Name, err)
			s.writeErrorDetail(w, http.StatusBadRequest, "Invalid name", err.Error())
			return
		}
		lst.Name = *req.Name
	}
	if req.OwnerID != nil {
		ownerID, err := strconv.ParseUint(*req.OwnerID, 10, 64)
		if err != nil {
			logDBInvalidInput("owner_user_id", *req.OwnerID, err)
			s.writeError(w, http.StatusBadRequest, "Invalid owner ID")
			return
		}
		lst.OwnerUserId = ownerID
	}

	if err := database.UpdateLst(s.db, lst); err != nil {
		s.writeResourceUpdateError(w, err, "List", "UpdateLst")
		return
	}

	s.writeResourceJSON(w, dbListToItem(lst))
}

func (s *Server) handleDBListDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := s.resolvePathID(w, r, "id", "list")
	if !ok {
		return
	}

	lst, err := database.GetLst(s.db, id)
	if !requireResource(lst, err, "List", func(c int, m string) { s.writeError(w, c, m) }) {
		return
	}

	// 先按实体生命周期（staged removal + journal）删除列表实体目录；
	// DelLst 的事务级联只删行，会留下无 journal 的孤儿媒体目录。
	if err := entitypkg.RemoveAllListEntities(s.db, id); err != nil {
		s.writeEntityMutationError(w, err, "List entity", "List entity directory already exists", "RemoveListEntity")
		return
	}

	if err := database.DelLst(s.db, id); err != nil {
		s.dbWriteError(w, err, "DelLst")
		return
	}

	s.writeResourceDeleted(w, "List")
}

// ============ User Entities 管理 ============

func (s *Server) handleDBUserEntities(w http.ResponseWriter, r *http.Request) {
	pagination := NewPagination(r)

	var whereConditions []string
	var args []interface{}

	if keyword := r.URL.Query().Get("q"); keyword != "" {
		cond, searchArgs := database.BuildSearchCondition([]string{"name"}, keyword)
		whereConditions = append(whereConditions, cond)
		args = append(args, searchArgs...)
	}

	if userID, ok, err := optionalUint64Query(r, "userId"); err != nil {
		logDBInvalidInput("userId", r.URL.Query().Get("userId"), err)
		s.writeError(w, http.StatusBadRequest, "Invalid user ID")
		return
	} else if ok {
		whereConditions = append(whereConditions, "user_id = ?")
		args = append(args, userID)
	}

	whereClause := strings.Join(whereConditions, " AND ")

	total, ok := s.countWithError(w, "user_entities", whereClause, args)
	if !ok {
		return
	}

	orderBy := pagination.BuildOrderBy(entitySortFields)
	entities, err := database.QueryUserEntities(s.db, whereClause, args, orderBy, pagination.PageSize, pagination.Offset)
	if err != nil {
		s.dbWriteError(w, err, "QueryUserEntities")
		return
	}

	items := make([]DBEntityItem, len(entities))
	for i, e := range entities {
		items[i] = dbEntityToItem(&e)
	}

	s.writeJSON(w, http.StatusOK, NewSuccessResponse(pagination.ToResponse(items, total)))
}

func (s *Server) handleDBUserEntityDetail(w http.ResponseWriter, r *http.Request) {
	id, ok := s.resolvePathID(w, r, "id", "entity")
	if !ok {
		return
	}

	entity, err := database.GetUserEntity(s.db, int(id))
	if !requireResource(entity, err, "Entity", func(c int, m string) { s.writeError(w, c, m) }) {
		return
	}

	s.writeResourceJSON(w, dbEntityToItem(entity))
}

func (s *Server) handleDBUserEntityUpdate(w http.ResponseWriter, r *http.Request) {
	id, ok := s.resolvePathID(w, r, "id", "entity")
	if !ok {
		return
	}

	var req struct {
		Name              *string `json:"name"`
		ParentDir         *string `json:"parent_dir"`
		MediaCount        *int32  `json:"media_count,omitempty"`
		LatestReleaseTime *string `json:"latest_release_time,omitempty"`
	}

	if !s.decodeBody(w, r, &req) {
		return
	}

	if req.ParentDir != nil {
		s.writeError(w, http.StatusBadRequest, "Modifying parent_dir is not allowed")
		return
	}

	entity, err := database.GetUserEntity(s.db, int(id))
	if !requireResource(entity, err, "Entity", func(c int, m string) { s.writeError(w, c, m) }) {
		return
	}

	if req.Name != nil {
		if err := validateFieldName(*req.Name); err != nil {
			logDBInvalidInput("name", *req.Name, err)
			s.writeErrorDetail(w, http.StatusBadRequest, "Invalid name", err.Error())
			return
		}
		if err := entitypkg.ValidateName(*req.Name); err != nil {
			logDBInvalidInput("name", *req.Name, err)
			s.writeErrorDetail(w, http.StatusBadRequest, "Invalid name", err.Error())
			return
		}
	}

	var parsedReleaseTime *time.Time
	if req.LatestReleaseTime != nil && *req.LatestReleaseTime != "" {
		value, err := time.Parse(time.RFC3339, *req.LatestReleaseTime)
		if err != nil {
			logDBInvalidInput("latest_release_time", *req.LatestReleaseTime, err)
			s.writeError(w, http.StatusBadRequest, "Invalid latest_release_time format, use RFC 3339 (e.g. 2024-12-18T15:30:00Z)")
			return
		}
		parsedReleaseTime = &value
	}

	var latestReleaseTime *sql.NullTime
	if req.LatestReleaseTime != nil {
		latestReleaseTime = &sql.NullTime{}
		if *req.LatestReleaseTime != "" {
			latestReleaseTime.Time = *parsedReleaseTime
			latestReleaseTime.Valid = true
		}
	}
	if req.MediaCount != nil || latestReleaseTime != nil {
		if err := database.UpdateUserEntityMetadata(s.db, int(id), req.MediaCount, latestReleaseTime); err != nil {
			s.writeEntityMutationError(w, err, "Entity", "Entity directory already exists", "UpdateUserEntityMetadata")
			return
		}
		if req.MediaCount != nil {
			entity.MediaCount = sql.NullInt32{Int32: *req.MediaCount, Valid: true}
		}
		if latestReleaseTime != nil {
			entity.LatestReleaseTime = *latestReleaseTime
		}
	}

	metadataUpdated := req.MediaCount != nil || latestReleaseTime != nil

	managedEntity := entitypkg.NewUserEntityFromRecord(s.db, entity)
	if req.Name != nil {
		if err := managedEntity.Rename(*req.Name); err != nil {
			if metadataUpdated {
				// 统计字段（media_count/latest_release_time）已先行提交；
				// 明确告知客户端避免误判为全部未生效。重试是幂等的。
				s.writeEntityMutationErrorWithDetail(w, err, "Entity", "Entity directory already exists",
					"RenameUserEntity", "statistics were saved but the name change was rejected")
				return
			}
			s.writeEntityMutationError(w, err, "Entity", "Entity directory already exists", "RenameUserEntity")
			return
		}
	}

	s.writeResourceJSON(w, dbEntityToItem(entity))
}

func (s *Server) handleDBUserEntityDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := s.resolvePathID(w, r, "id", "entity")
	if !ok {
		return
	}

	entity, err := database.GetUserEntity(s.db, int(id))
	if !requireResource(entity, err, "Entity", func(c int, m string) { s.writeError(w, c, m) }) {
		return
	}

	managedEntity := entitypkg.NewUserEntityFromRecord(s.db, entity)
	if err := managedEntity.Remove(); err != nil {
		s.writeEntityMutationError(w, err, "Entity", "Entity directory already exists", "RemoveUserEntity")
		return
	}

	s.writeResourceDeleted(w, "Entity")
}

func (s *Server) writeEntityMutationError(w http.ResponseWriter, err error, resource, pathConflictMessage, operation string) {
	s.writeEntityMutationErrorWithDetail(w, err, resource, pathConflictMessage, operation, "")
}

// writeEntityMutationErrorWithDetail 与 writeEntityMutationError 相同，但允许
// 附加一条用户安全的提示（例如"统计字段已保存但改名被拒绝"）。detail 只
// 拼进 409 的用户文案，不包含原始错误。
func (s *Server) writeEntityMutationErrorWithDetail(w http.ResponseWriter, err error, resource, pathConflictMessage, operation, detail string) {
	// 统一哨兵：直连 database 的调用点（如 UpdateUserEntityMetadata）返回
	// database.ErrEntityNotFound，与 entity 层错误在此一并翻译，switch 只需
	// 匹配 entity.ErrNotFound。TranslateError 幂等，entity 层错误原样通过。
	err = entitypkg.TranslateError(err)
	switch {
	case errors.Is(err, entitypkg.ErrNotFound):
		s.writeError(w, http.StatusNotFound, resource+" not found")
	case errors.Is(err, entitypkg.ErrPathConflict):
		message := pathConflictMessage
		if detail != "" {
			message += "; " + detail
		}
		s.writeErrorDetail(w, http.StatusConflict, message, err.Error())
	case errors.Is(err, entitypkg.ErrConcurrentUpdate):
		message := resource + " changed concurrently"
		if detail != "" {
			message += "; " + detail
		}
		s.writeErrorDetail(w, http.StatusConflict, message, err.Error())
	case errors.Is(err, fs.ErrPermission):
		// 目录或其中的文件被其它程序占用、只读或权限不足：这是可重试的
		// 客户端状态，不是服务端故障，给出可行动文案。
		message := resource + " directory is in use, read-only, or not writable"
		if detail != "" {
			message += "; " + detail
		}
		s.writeErrorDetail(w, http.StatusConflict, message, err.Error())
	default:
		s.dbWriteError(w, err, operation)
	}
}

// batchLoadListNames 批量加载列表实体关联的列表名称。
func (s *Server) batchLoadListNames(entities []database.LstEntity) map[uint64]string {
	names := make(map[uint64]string, len(entities))
	if s.db == nil || len(entities) == 0 {
		return names
	}
	ids := make([]uint64, 0, len(entities))
	for i := range entities {
		if entities[i].LstId >= 0 {
			ids = append(ids, uint64(entities[i].LstId))
		}
	}
	lists, err := database.GetLstsByIDs(s.db, ids)
	if err != nil {
		log.Warnf("[db] Batch list name load failed error=%q", err.Error())
		return names
	}
	for id, lst := range lists {
		if lst != nil {
			names[id] = lst.Name
		}
	}
	return names
}

// batchLoadListEntityNames 批量加载用户链接关联的列表实体名称。
func (s *Server) batchLoadListEntityNames(links []database.UserLink) map[int]string {
	names := make(map[int]string, len(links))
	if s.db == nil || len(links) == 0 {
		return names
	}
	ids := make([]int, 0, len(links))
	for i := range links {
		ids = append(ids, int(links[i].ParentLstEntityId))
	}
	entities, err := database.GetLstEntitiesByIDs(s.db, ids)
	if err != nil {
		log.Warnf("[db] Batch list entity name load failed error=%q", err.Error())
		return names
	}
	for id, ent := range entities {
		if ent != nil {
			names[id] = ent.Name
		}
	}
	return names
}

// ============ List Entities 管理（新增） ============

func (s *Server) handleDBListEntities(w http.ResponseWriter, r *http.Request) {
	pagination := NewPagination(r)

	var whereConditions []string
	var args []interface{}

	if keyword := r.URL.Query().Get("q"); keyword != "" {
		cond, searchArgs := database.BuildSearchCondition([]string{"name"}, keyword)
		whereConditions = append(whereConditions, cond)
		args = append(args, searchArgs...)
	}

	if listID, ok, err := optionalUint64Query(r, "listId"); err != nil {
		logDBInvalidInput("listId", r.URL.Query().Get("listId"), err)
		s.writeError(w, http.StatusBadRequest, "Invalid list ID")
		return
	} else if ok {
		whereConditions = append(whereConditions, "lst_id = ?")
		args = append(args, listID)
	}

	whereClause := strings.Join(whereConditions, " AND ")

	total, ok := s.countWithError(w, "lst_entities", whereClause, args)
	if !ok {
		return
	}

	orderBy := pagination.BuildOrderBy(lstEntitySortFields)
	entities, err := database.QueryLstEntities(s.db, whereClause, args, orderBy, pagination.PageSize, pagination.Offset)
	if err != nil {
		s.dbWriteError(w, err, "QueryLstEntities")
		return
	}

	items := make([]DBListEntityItem, len(entities))
	lstNames := s.batchLoadListNames(entities)
	for i, e := range entities {
		var lstName string
		if e.LstId >= 0 {
			lstName = lstNames[uint64(e.LstId)]
		}
		items[i] = dbLstEntityToItem(&e, lstName)
	}

	s.writeJSON(w, http.StatusOK, NewSuccessResponse(pagination.ToResponse(items, total)))
}

func (s *Server) handleDBListEntityDetail(w http.ResponseWriter, r *http.Request) {
	id, ok := s.resolvePathID(w, r, "id", "list entity")
	if !ok {
		return
	}

	entity, err := database.GetLstEntity(s.db, int(id))
	if !requireResource(entity, err, "List entity", func(c int, m string) { s.writeError(w, c, m) }) {
		return
	}

	lstName := s.getListName(uint64(entity.LstId))

	s.writeResourceJSON(w, dbLstEntityToItem(entity, lstName))
}

func (s *Server) handleDBListEntityUpdate(w http.ResponseWriter, r *http.Request) {
	id, ok := s.resolvePathID(w, r, "id", "list entity")
	if !ok {
		return
	}

	var req struct {
		Name      *string `json:"name"`
		ParentDir *string `json:"parent_dir"`
	}

	if !s.decodeBody(w, r, &req) {
		return
	}

	if req.ParentDir != nil {
		s.writeError(w, http.StatusBadRequest, "Modifying parent_dir is not allowed")
		return
	}

	entity, err := database.GetLstEntity(s.db, int(id))
	if !requireResource(entity, err, "List entity", func(c int, m string) { s.writeError(w, c, m) }) {
		return
	}

	if req.Name != nil {
		if err := validateFieldName(*req.Name); err != nil {
			logDBInvalidInput("name", *req.Name, err)
			s.writeErrorDetail(w, http.StatusBadRequest, "Invalid name", err.Error())
			return
		}
		if err := entitypkg.ValidateName(*req.Name); err != nil {
			logDBInvalidInput("name", *req.Name, err)
			s.writeErrorDetail(w, http.StatusBadRequest, "Invalid name", err.Error())
			return
		}
		managedEntity := entitypkg.NewListEntityFromRecord(s.db, entity)
		if err := managedEntity.Rename(*req.Name); err != nil {
			s.writeEntityMutationError(w, err, "List entity", "List entity directory already exists", "RenameListEntity")
			return
		}
	}

	lstName := s.getListName(uint64(entity.LstId))

	s.writeResourceJSON(w, dbLstEntityToItem(entity, lstName))
}

func (s *Server) handleDBListEntityDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := s.resolvePathID(w, r, "id", "list entity")
	if !ok {
		return
	}

	entity, err := database.GetLstEntity(s.db, int(id))
	if !requireResource(entity, err, "List entity", func(c int, m string) { s.writeError(w, c, m) }) {
		return
	}

	managedEntity := entitypkg.NewListEntityFromRecord(s.db, entity)
	if err := managedEntity.Remove(); err != nil {
		s.writeEntityMutationError(w, err, "List entity", "List entity directory already exists", "RemoveListEntity")
		return
	}

	s.writeResourceDeleted(w, "List entity")
}

// ============ User Links 管理（新增） ============

func (s *Server) handleDBUserLinks(w http.ResponseWriter, r *http.Request) {
	pagination := NewPagination(r)

	var whereConditions []string
	var args []interface{}

	if userID, ok, err := optionalUint64Query(r, "userId"); err != nil {
		logDBInvalidInput("userId", r.URL.Query().Get("userId"), err)
		s.writeError(w, http.StatusBadRequest, "Invalid user ID")
		return
	} else if ok {
		whereConditions = append(whereConditions, "user_id = ?")
		args = append(args, userID)
	}

	if listEntityID, ok, err := optionalUint64Query(r, "listEntityId"); err != nil {
		logDBInvalidInput("listEntityId", r.URL.Query().Get("listEntityId"), err)
		s.writeError(w, http.StatusBadRequest, "Invalid list entity ID")
		return
	} else if ok {
		whereConditions = append(whereConditions, "parent_lst_entity_id = ?")
		args = append(args, listEntityID)
	}

	// 搜索关键词
	if keyword := r.URL.Query().Get("q"); keyword != "" {
		cond, searchArgs := database.BuildSearchCondition(
			[]string{"name"},
			keyword,
		)
		whereConditions = append(whereConditions, cond)
		args = append(args, searchArgs...)
	}

	whereClause := strings.Join(whereConditions, " AND ")

	total, ok := s.countWithError(w, "user_links", whereClause, args)
	if !ok {
		return
	}

	orderBy := pagination.BuildOrderBy(linkSortFields)
	links, err := database.QueryUserLinks(s.db, whereClause, args, orderBy, pagination.PageSize, pagination.Offset)
	if err != nil {
		s.dbWriteError(w, err, "QueryUserLinks")
		return
	}

	items := make([]DBUserLinkItem, len(links))
	entNames := s.batchLoadListEntityNames(links)
	for i, l := range links {
		items[i] = dbUserLinkToItem(&l, entNames[int(l.ParentLstEntityId)])
	}

	s.writeJSON(w, http.StatusOK, NewSuccessResponse(pagination.ToResponse(items, total)))
}

func (s *Server) handleDBUserLinkDetail(w http.ResponseWriter, r *http.Request) {
	id, ok := s.resolvePathID(w, r, "id", "user link")
	if !ok {
		return
	}

	link, err := database.GetUserLinkById(s.db, int32(id))
	if !requireResource(link, err, "User link", func(c int, m string) { s.writeError(w, c, m) }) {
		return
	}

	lstEntName := s.getListEntityName(int(link.ParentLstEntityId))

	s.writeResourceJSON(w, dbUserLinkToItem(link, lstEntName))
}

func (s *Server) handleDBUserLinkUpdate(w http.ResponseWriter, r *http.Request) {
	id, ok := s.resolvePathID(w, r, "id", "user link")
	if !ok {
		return
	}

	var req struct {
		Name *string `json:"name"`
	}

	if !s.decodeBody(w, r, &req) {
		return
	}

	link, err := database.GetUserLinkById(s.db, int32(id))
	if !requireResource(link, err, "User link", func(c int, m string) { s.writeError(w, c, m) }) {
		return
	}

	if req.Name != nil {
		if err := validateFieldName(*req.Name); err != nil {
			logDBInvalidInput("name", *req.Name, err)
			s.writeErrorDetail(w, http.StatusBadRequest, "Invalid name", err.Error())
			return
		}
		if *req.Name != link.Name {
			oldPath := userLinkPath(s.db, link)
			candidate := &database.UserLink{Name: *req.Name, ParentLstEntityId: link.ParentLstEntityId}
			newPath := userLinkPath(s.db, candidate)
			// 避免 Linux/POSIX 下 os.Rename 静默覆盖同名链接文件。
			if oldPath != "" && newPath != "" && !sameFilePath(oldPath, newPath) {
				if _, statErr := os.Lstat(newPath); statErr == nil {
					s.writeEntityMutationError(w, fmt.Errorf("%w: user link target %q already exists", entitypkg.ErrPathConflict, newPath), "User link", "User link target already exists", "RenameUserLinkFile")
					return
				} else if !os.IsNotExist(statErr) {
					s.writeEntityMutationError(w, statErr, "User link", "", "RenameUserLinkFile")
					return
				}
			}
			moved, moveErr := renameUserLinkFile(oldPath, newPath)
			if moveErr != nil {
				s.writeEntityMutationError(w, moveErr, "User link", "", "RenameUserLinkFile")
				return
			}
			if err := database.UpdateUserLink(s.db, link.Id, *req.Name); err != nil {
				// 数据库失败时把文件移回原位，保持 DB 与磁盘一致。
				if moved {
					if _, rollbackErr := renameUserLinkFile(newPath, oldPath); rollbackErr != nil {
						log.Errorf("[api] User link rename rollback failed path=%q error=%q", logging.Path(newPath), rollbackErr.Error())
					}
				}
				s.writeResourceUpdateError(w, err, "User link", "UpdateUserLink")
				return
			}
			link.Name = *req.Name
		}
	}

	lstEntName := s.getListEntityName(int(link.ParentLstEntityId))

	s.writeResourceJSON(w, dbUserLinkToItem(link, lstEntName))
}

func (s *Server) handleDBUserLinkDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := s.resolvePathID(w, r, "id", "user link")
	if !ok {
		return
	}

	link, err := database.GetUserLinkById(s.db, int32(id))
	if !requireResource(link, err, "User link", func(c int, m string) { s.writeError(w, c, m) }) {
		return
	}

	// 暂存删除磁盘链接再删行：删文件失败（被占用/无权限）就保留行，避免孤儿文件；
	// 数据库删除失败时把链接文件改回原名。
	staged, err := stageUserLinkRemoval(userLinkPath(s.db, link))
	if err != nil {
		s.writeEntityMutationError(w, err, "User link", "", "RemoveUserLinkFile")
		return
	}

	if err := database.DelUserLink(s.db, int32(id)); err != nil {
		rollbackStagedLinkRemovals([]*stagedLinkRemoval{staged})
		s.writeResourceUpdateError(w, err, "User link", "DelUserLink")
		return
	}
	commitStagedLinkRemovals([]*stagedLinkRemoval{staged})

	s.writeResourceDeleted(w, "User link")
}

// ============ User Previous Names 查询（新增） ============

func (s *Server) handleDBUserPreviousNames(w http.ResponseWriter, r *http.Request) {
	id, ok := s.resolvePathID(w, r, "id", "user")
	if !ok {
		return
	}

	pagination := NewPagination(r)

	whereClause := "pn.user_id = ?"
	args := []interface{}{id}

	tableExpr := "user_previous_names pn LEFT JOIN users u ON pn.user_id = u.id"
	total, ok2 := s.countWithError(w, tableExpr, whereClause, args)
	if !ok2 {
		return
	}

	orderBy := pagination.BuildOrderBy(prevNameSortFields)
	names, err := database.QueryAllUserPreviousNames(s.db, whereClause, args, orderBy, pagination.PageSize, pagination.Offset)
	if err != nil {
		s.dbWriteError(w, err, "QueryAllUserPreviousNames")
		return
	}

	items := make([]DBUserPreviousNameItem, len(names))
	for i, n := range names {
		items[i] = dbPrevNameToItem(&n)
	}

	s.writeJSON(w, http.StatusOK, NewSuccessResponse(pagination.ToResponse(items, total)))
}

// ============ 子资源快捷端点 ============

// handleDBUserEntitiesByUserID 获取指定用户的所有实体
func (s *Server) handleDBUserEntitiesByUserID(w http.ResponseWriter, r *http.Request) {
	id, ok := s.resolvePathID(w, r, "id", "user")
	if !ok {
		return
	}

	pagination := NewPagination(r)
	whereClause := "user_id = ?"
	args := []interface{}{id}

	total, ok2 := s.countWithError(w, "user_entities", whereClause, args)
	if !ok2 {
		return
	}

	orderBy := pagination.BuildOrderBy(entitySortFields)
	entities, err := database.QueryUserEntities(s.db, whereClause, args, orderBy, pagination.PageSize, pagination.Offset)
	if err != nil {
		s.dbWriteError(w, err, "QueryUserEntities")
		return
	}

	items := make([]DBEntityItem, len(entities))
	for i, e := range entities {
		items[i] = dbEntityToItem(&e)
	}

	s.writeJSON(w, http.StatusOK, NewSuccessResponse(pagination.ToResponse(items, total)))
}

// handleDBUserLinksByUserID 获取指定用户的所有链接
func (s *Server) handleDBUserLinksByUserID(w http.ResponseWriter, r *http.Request) {
	id, ok := s.resolvePathID(w, r, "id", "user")
	if !ok {
		return
	}

	pagination := NewPagination(r)
	whereClause := "user_id = ?"
	args := []interface{}{id}

	total, ok2 := s.countWithError(w, "user_links", whereClause, args)
	if !ok2 {
		return
	}

	orderBy := pagination.BuildOrderBy(linkSortFields)
	links, err := database.QueryUserLinks(s.db, whereClause, args, orderBy, pagination.PageSize, pagination.Offset)
	if err != nil {
		s.dbWriteError(w, err, "QueryUserLinks")
		return
	}

	items := make([]DBUserLinkItem, len(links))
	entNames := s.batchLoadListEntityNames(links)
	for i, l := range links {
		items[i] = dbUserLinkToItem(&l, entNames[int(l.ParentLstEntityId)])
	}

	s.writeJSON(w, http.StatusOK, NewSuccessResponse(pagination.ToResponse(items, total)))
}

// handleDBLstEntitiesByListID 获取指定列表的所有实体
func (s *Server) handleDBLstEntitiesByListID(w http.ResponseWriter, r *http.Request) {
	id, ok := s.resolvePathID(w, r, "id", "list")
	if !ok {
		return
	}

	pagination := NewPagination(r)
	whereClause := "lst_id = ?"
	args := []interface{}{id}

	total, ok2 := s.countWithError(w, "lst_entities", whereClause, args)
	if !ok2 {
		return
	}

	orderBy := pagination.BuildOrderBy(lstEntitySortFields)
	entities, err := database.QueryLstEntities(s.db, whereClause, args, orderBy, pagination.PageSize, pagination.Offset)
	if err != nil {
		s.dbWriteError(w, err, "QueryLstEntities")
		return
	}

	items := make([]DBListEntityItem, len(entities))
	lstNames := s.batchLoadListNames(entities)
	for i, e := range entities {
		var lstName string
		if e.LstId >= 0 {
			lstName = lstNames[uint64(e.LstId)]
		}
		items[i] = dbLstEntityToItem(&e, lstName)
	}

	s.writeJSON(w, http.StatusOK, NewSuccessResponse(pagination.ToResponse(items, total)))
}

// handleDBStats 返回各表记录数
func (s *Server) handleDBStats(w http.ResponseWriter, _ *http.Request) {
	tables := []string{
		"users",
		"lsts",
		"user_entities",
		"lst_entities",
		"user_links",
		"user_previous_names",
	}

	stats := make(map[string]int, len(tables))
	for _, table := range tables {
		count, err := database.Count(s.db, table, nil)
		if err != nil {
			log.Errorf("[db] Count failed table=%s error=%q", table, err.Error())
			s.writeError(w, http.StatusInternalServerError, "Database query failed")
			return
		}
		stats[table] = count
	}

	s.writeJSON(w, http.StatusOK, NewSuccessResponse(stats))
}

// ============ Previous Names 全局列表 ============

func (s *Server) handleDBPreviousNames(w http.ResponseWriter, r *http.Request) {
	pagination := NewPagination(r)

	var whereConditions []string
	var args []interface{}

	// 可选：按 user_id 筛选
	if userID, ok, err := optionalUint64Query(r, "userId"); err != nil {
		logDBInvalidInput("userId", r.URL.Query().Get("userId"), err)
		s.writeError(w, http.StatusBadRequest, "Invalid user ID")
		return
	} else if ok {
		whereConditions = append(whereConditions, "pn.user_id = ?")
		args = append(args, userID)
	}

	// 搜索关键词（pn.screen_name、pn.name、u.screen_name）
	if keyword := r.URL.Query().Get("q"); keyword != "" {
		cond, searchArgs := database.BuildSearchCondition(
			[]string{"pn.screen_name", "pn.name", "u.screen_name"},
			keyword,
		)
		// 纵深防御：BuildSearchCondition 对非法字段静默跳过，若字段列表
		// 将来混入非法标识符，cond 为空时必须跳过拼接，避免悬空 AND。
		if cond != "" {
			whereConditions = append(whereConditions, cond)
			args = append(args, searchArgs...)
		}
	}

	// 基础条件：只统计有多条记录的用户（实际改过名的）
	baseWhere := "pn.user_id IN (SELECT user_id FROM user_previous_names GROUP BY user_id HAVING COUNT(*) > 1)"
	var whereClause string
	if len(whereConditions) > 0 {
		whereClause = baseWhere + " AND " + strings.Join(whereConditions, " AND ")
	} else {
		whereClause = baseWhere
	}

	tableExpr := "user_previous_names pn LEFT JOIN users u ON pn.user_id = u.id"
	total, ok := s.countWithError(w, tableExpr, whereClause, args)
	if !ok {
		return
	}

	orderBy := pagination.BuildOrderBy(prevNameSortFields)
	names, err := database.QueryAllUserPreviousNames(s.db, whereClause, args, orderBy, pagination.PageSize, pagination.Offset)
	if err != nil {
		s.dbWriteError(w, err, "QueryAllUserPreviousNames")
		return
	}

	items := make([]DBUserPreviousNameItem, len(names))
	for i, n := range names {
		items[i] = dbPrevNameToItem(&n)
	}

	s.writeJSON(w, http.StatusOK, NewSuccessResponse(pagination.ToResponse(items, total)))
}

// ============ 辅助函数 ============

// validateFieldName 校验数据库字段 Name 的值，拒绝空串和超长值。
func validateFieldName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return fmt.Errorf("must not be empty")
	}
	if len(trimmed) > 250 {
		return fmt.Errorf("must not exceed 250 characters")
	}
	return nil
}

// validateScreenName 校验 Twitter screen name 格式（复用 utils.IsValidScreenName）。
func validateScreenName(name string) error {
	if !utils.IsValidScreenName(name) {
		return fmt.Errorf("must be 1-15 characters (letters, digits, underscores)")
	}
	return nil
}
