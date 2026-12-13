package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/unkmonster/tmd/internal/database"
	"github.com/unkmonster/tmd/internal/logging"
	"github.com/unkmonster/tmd/internal/service"
	"github.com/unkmonster/tmd/internal/utils"
)

const (
	maxUploadRequestSize = 1 << 30
	maxUploadFileSize    = 400 << 20
	maxUploadMemory      = 32 << 20
)

// enqueueTask 入队任务。入队失败（队列已关闭/不可用）时把任务转为 Failed
// 终态并返回错误，调用方不应再向客户端回复"已排队"成功。
func (s *Server) enqueueTask(task *Task, run func(ctx context.Context, taskID string, reporter service.ProgressReporter) error) error {
	if s.downloadQueue == nil {
		err := errors.New("download queue not available")
		s.taskManager.SetTaskError(task.ID, err)
		return err
	}
	if err := s.downloadQueue.Enqueue(task, run); err != nil {
		s.taskManager.SetTaskError(task.ID, err)
		log.Warnf("[tasks] Enqueue rejected task_id=%s type=%s error=%q", task.ID, task.Type, err.Error())
		return err
	}
	return nil
}

// writeTaskAdmissionError maps queue admission failures to HTTP 500/503 responses.
func (s *Server) writeTaskAdmissionError(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrQueueClosed) {
		s.writeError(w, http.StatusServiceUnavailable, "Task rejected during shutdown")
	} else {
		s.writeError(w, http.StatusInternalServerError, "Failed to create task")
	}
}

// buildAndEnqueueTask admits an existing HTTP task through the same mapper and
// queue path used by bot, scheduler, and system tasks. It writes a 500/503
// response on rejection, and callers must return immediately when it is false.
// Upload variants still build the mapper result directly so they can wrap it
// with temporary-upload cleanup.
func (s *Server) buildAndEnqueueTask(w http.ResponseWriter, task *Task) bool {
	if err := s.EnqueueTask(task); err != nil {
		s.writeTaskAdmissionError(w, err)
		return false
	}
	return true
}

func (s *Server) enqueueHTTPDownloadTask(w http.ResponseWriter, taskType TaskType, data interface{}) (string, TaskStatus, bool) {
	taskID, status, err := s.createAndEnqueueTask(taskType, data, TaskCreateOptions{})
	if err != nil {
		s.writeTaskAdmissionError(w, err)
		return "", "", false
	}
	return taskID, status, true
}

// EnqueueTask builds and queues a task created outside HTTP handlers, such as
// bot commands. It keeps those entrypoints on the same execution path as the API.
func (s *Server) EnqueueTask(task *Task) error {
	if task == nil {
		return errors.New("task is nil")
	}
	if s.downloadQueue == nil {
		err := errors.New("download queue not available")
		s.taskManager.SetTaskError(task.ID, err)
		return err
	}
	runFunc, err := s.buildTaskRunFunc(task)
	if err != nil {
		s.taskManager.SetTaskError(task.ID, err)
		log.Errorf("[tasks] Run function build failed task_id=%s type=%s error=%q", task.ID, task.Type, err.Error())
		return err
	}
	return s.enqueueTask(task, runFunc)
}

// createAndEnqueueTask is the canonical admission path for producers that do
// not need to customize the task runner. It captures the initial status before
// the queue worker can advance the task, preserving the HTTP 202 contract.
func (s *Server) createAndEnqueueTask(taskType TaskType, data interface{}, options TaskCreateOptions) (string, TaskStatus, error) {
	task := s.taskManager.CreateTaskWithOptions(taskType, data, options)
	taskID := task.ID
	status := task.Status
	if err := s.EnqueueTask(task); err != nil {
		return taskID, status, err
	}
	return taskID, status, nil
}

func formatTaskMarkTime(timestamp *time.Time) *string {
	if timestamp == nil {
		return nil
	}
	// RFC3339 携带时区偏移（JSON 解析出的 Z 输入保持 UTC），避免下游把
	// UTC 墙钟按服务器本地时区二次解释导致标记时间偏移。
	formatted := timestamp.Format(time.RFC3339)
	return &formatted
}

func (s *Server) screenNameFromPath(w http.ResponseWriter, r *http.Request) (string, bool) {
	screenName := utils.NormalizeScreenName(r.PathValue("screen_name"))

	if !utils.IsValidScreenName(screenName) {
		s.writeError(w, http.StatusBadRequest, "Invalid screen name format")
		return "", false
	}

	return screenName, true
}

func (s *Server) handleUserDownloadRoute(w http.ResponseWriter, r *http.Request) {
	screenName, ok := s.screenNameFromPath(w, r)
	if !ok {
		return
	}
	s.handleUserDownload(w, r, screenName)
}

func (s *Server) handleUserProfileRoute(w http.ResponseWriter, r *http.Request) {
	screenName, ok := s.screenNameFromPath(w, r)
	if !ok {
		return
	}
	s.handleUserProfile(w, r, screenName)
}

func (s *Server) handleUserMarkRoute(w http.ResponseWriter, r *http.Request) {
	screenName, ok := s.screenNameFromPath(w, r)
	if !ok {
		return
	}
	s.handleUserMark(w, r, screenName)
}

func (s *Server) handleFollowingDownloadRoute(w http.ResponseWriter, r *http.Request) {
	screenName, ok := s.screenNameFromPath(w, r)
	if !ok {
		return
	}
	s.handleFollowingDownload(w, r, screenName)
}

func (s *Server) handleFollowingMarkRoute(w http.ResponseWriter, r *http.Request) {
	screenName, ok := s.screenNameFromPath(w, r)
	if !ok {
		return
	}
	s.handleFollowingMark(w, r, screenName)
}

func (s *Server) handleUserDownload(w http.ResponseWriter, r *http.Request, screenName string) {
	var req UserDownloadTaskData
	if !s.decodeOptionalBody(w, r, "user_download", &req) {
		return
	}
	req.ScreenName = screenName

	taskID, status, ok := s.enqueueHTTPDownloadTask(w, TaskTypeUserDownload, &req)
	if !ok {
		return
	}

	s.writeJSON(w, http.StatusAccepted, NewSuccessResponse(map[string]interface{}{
		"message":        "Download task queued successfully",
		"task_id":        taskID,
		"status":         status,
		"screen_name":    req.ScreenName,
		"auto_follow":    req.AutoFollow,
		"follow_members": req.FollowMembers,
		"skip_profile":   req.SkipProfile,
		"no_retry":       req.NoRetry,
	}))
}

func (s *Server) handleUserProfile(w http.ResponseWriter, _ *http.Request, screenName string) {
	req := ProfileDownloadTaskData{ScreenName: screenName}

	taskID, status, ok := s.enqueueHTTPDownloadTask(w, TaskTypeProfileDownload, &req)
	if !ok {
		return
	}

	s.writeJSON(w, http.StatusAccepted, NewSuccessResponse(map[string]interface{}{
		"message":     "Profile download task queued",
		"task_id":     taskID,
		"status":      status,
		"screen_name": req.ScreenName,
	}))
}

func (s *Server) handleUserMark(w http.ResponseWriter, r *http.Request, screenName string) {
	var req MarkDownloadedTaskData
	if !s.decodeOptionalBody(w, r, "user_mark", &req) {
		return
	}
	req.ScreenName = screenName

	taskID, status, ok := s.enqueueHTTPDownloadTask(w, TaskTypeMarkDownloaded, &req)
	if !ok {
		return
	}

	s.writeJSON(w, http.StatusAccepted, NewSuccessResponse(map[string]interface{}{
		"message":     "Mark downloaded task queued",
		"task_id":     taskID,
		"status":      status,
		"screen_name": req.ScreenName,
		"timestamp":   req.Timestamp,
	}))
}

func (s *Server) handleListMark(w http.ResponseWriter, r *http.Request, listID uint64) {
	var req ListMarkDownloadedTaskData
	if !s.decodeOptionalBody(w, r, "list_mark", &req) {
		return
	}
	req.ListID = StringUint64(listID)

	taskID, status, ok := s.enqueueHTTPDownloadTask(w, TaskTypeMarkDownloaded, &req)
	if !ok {
		return
	}

	s.writeJSON(w, http.StatusAccepted, NewSuccessResponse(map[string]interface{}{
		"message":   "Mark list downloaded task queued",
		"task_id":   taskID,
		"status":    status,
		"list_id":   StringUint64(listID),
		"timestamp": req.Timestamp,
	}))
}

func (s *Server) handleFollowingMark(w http.ResponseWriter, r *http.Request, screenName string) {
	var req FollowingMarkDownloadedTaskData
	if !s.decodeOptionalBody(w, r, "following_mark", &req) {
		return
	}
	req.ScreenName = screenName

	taskID, status, ok := s.enqueueHTTPDownloadTask(w, TaskTypeMarkDownloaded, &req)
	if !ok {
		return
	}

	s.writeJSON(w, http.StatusAccepted, NewSuccessResponse(map[string]interface{}{
		"message":     "Mark following downloaded task queued",
		"task_id":     taskID,
		"status":      status,
		"screen_name": screenName,
		"timestamp":   req.Timestamp,
	}))
}

func (s *Server) handleFollowingDownload(w http.ResponseWriter, r *http.Request, screenName string) {
	var req FollowingDownloadTaskData
	if !s.decodeOptionalBody(w, r, "following_download", &req) {
		return
	}
	req.ScreenName = screenName

	taskID, status, ok := s.enqueueHTTPDownloadTask(w, TaskTypeFollowingDownload, &req)
	if !ok {
		return
	}

	s.writeJSON(w, http.StatusAccepted, NewSuccessResponse(map[string]interface{}{
		"message":        "Following download task queued successfully",
		"task_id":        taskID,
		"status":         status,
		"screen_name":    req.ScreenName,
		"auto_follow":    req.AutoFollow,
		"follow_members": req.FollowMembers,
		"skip_profile":   req.SkipProfile,
		"no_retry":       req.NoRetry,
	}))
}

func (s *Server) listIDFromPath(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	listID, err := strconv.ParseUint(r.PathValue("list_id"), 10, 64)
	if err != nil {
		log.Debugf("[download] Invalid list ID value=%q error=%q", r.PathValue("list_id"), err.Error())
		s.writeError(w, http.StatusBadRequest, "Invalid list ID")
		return 0, false
	}

	// 校验 listID 有效性（必须大于 0）
	if listID == 0 {
		s.writeError(w, http.StatusBadRequest, "Invalid list ID")
		return 0, false
	}

	return listID, true
}

func (s *Server) handleListDownloadRoute(w http.ResponseWriter, r *http.Request) {
	listID, ok := s.listIDFromPath(w, r)
	if !ok {
		return
	}
	s.handleListDownload(w, r, listID)
}

func (s *Server) handleListProfileRoute(w http.ResponseWriter, r *http.Request) {
	listID, ok := s.listIDFromPath(w, r)
	if !ok {
		return
	}
	s.handleListProfile(w, r, listID)
}

func (s *Server) handleListMarkRoute(w http.ResponseWriter, r *http.Request) {
	listID, ok := s.listIDFromPath(w, r)
	if !ok {
		return
	}
	s.handleListMark(w, r, listID)
}

func (s *Server) handleListDownload(w http.ResponseWriter, r *http.Request, listID uint64) {
	var req ListDownloadTaskData
	if !s.decodeOptionalBody(w, r, "list_download", &req) {
		return
	}
	req.ListID = StringUint64(listID)

	taskID, status, ok := s.enqueueHTTPDownloadTask(w, TaskTypeListDownload, &req)
	if !ok {
		return
	}

	s.writeJSON(w, http.StatusAccepted, NewSuccessResponse(map[string]interface{}{
		"message":        "List download task queued",
		"task_id":        taskID,
		"status":         status,
		"list_id":        StringUint64(listID),
		"skip_profile":   req.SkipProfile,
		"auto_follow":    req.AutoFollow,
		"follow_members": req.FollowMembers,
		"no_retry":       req.NoRetry,
	}))
}

func (s *Server) handleListProfile(w http.ResponseWriter, _ *http.Request, listID uint64) {
	req := ListProfileTaskData{ListID: StringUint64(listID)}

	taskID, status, ok := s.enqueueHTTPDownloadTask(w, TaskTypeListProfile, &req)
	if !ok {
		return
	}

	s.writeJSON(w, http.StatusAccepted, NewSuccessResponse(map[string]interface{}{
		"message": "List profile download task queued",
		"task_id": taskID,
		"status":  status,
		"list_id": StringUint64(listID),
	}))
}

func (s *Server) handleJsonFileDownload(w http.ResponseWriter, r *http.Request) {
	if isMultipartRequest(r) {
		s.handleJSONUpload(w, r, "json", TaskTypeJsonFileDownload, "JSON file upload task queued")
		return
	}

	var req JsonFileDownloadTaskData
	if !s.decodeBodyWithLimit(w, r, defaultJSONBodyLimit, "download", false, &req) {
		return
	}
	if len(req.Paths) == 0 {
		s.writeError(w, http.StatusBadRequest, "Paths are required")
		return
	}

	taskID, status, ok := s.enqueueHTTPDownloadTask(w, TaskTypeJsonFileDownload, &req)
	if !ok {
		return
	}

	s.writeJSON(w, http.StatusAccepted, NewSuccessResponse(map[string]interface{}{
		"message":  "JSON file download task queued",
		"task_id":  taskID,
		"status":   status,
		"paths":    req.Paths,
		"no_retry": req.NoRetry,
	}))
}

func (s *Server) handleJsonFolderDownload(w http.ResponseWriter, r *http.Request) {
	if isMultipartRequest(r) {
		s.handleJSONUpload(w, r, "loongtweet", TaskTypeJsonFolderDownload, "LoongTweet upload task queued")
		return
	}

	var req JsonFolderDownloadTaskData
	if !s.decodeBodyWithLimit(w, r, defaultJSONBodyLimit, "download", false, &req) {
		return
	}
	if len(req.Paths) == 0 {
		s.writeError(w, http.StatusBadRequest, "Paths are required")
		return
	}

	taskID, status, ok := s.enqueueHTTPDownloadTask(w, TaskTypeJsonFolderDownload, &req)
	if !ok {
		return
	}

	s.writeJSON(w, http.StatusAccepted, NewSuccessResponse(map[string]interface{}{
		"message":  "JSON folder download task queued",
		"task_id":  taskID,
		"status":   status,
		"paths":    req.Paths,
		"no_retry": req.NoRetry,
	}))
}

func (s *Server) handleJSONUpload(w http.ResponseWriter, r *http.Request, uploadKind string, taskType TaskType, message string) {
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadRequestSize)

	paths, uploadDir, err := s.saveUploadedJSONFiles(r, uploadKind)
	if err != nil {
		if uploadDir != "" {
			_ = os.RemoveAll(uploadDir)
		}
		log.Errorf("[upload] Save failed kind=%s upload_dir=%q error=%q", uploadKind, logging.Path(uploadDir), err.Error())
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			s.writeError(w, http.StatusRequestEntityTooLarge, "Upload too large")
		} else if strings.HasPrefix(err.Error(), "failed to create upload") ||
			strings.HasPrefix(err.Error(), "failed to save uploaded") ||
			strings.HasPrefix(err.Error(), "failed to open uploaded") {
			s.writeError(w, http.StatusInternalServerError, "Failed to process uploaded file")
		} else {
			s.writeError(w, http.StatusBadRequest, "Invalid upload")
		}
		return
	}

	noRetry := parseMultipartNoRetry(r)
	var data interface{}
	if taskType == TaskTypeJsonFolderDownload {
		data = &JsonFolderDownloadTaskData{
			Paths:      []string{uploadDir},
			NoRetry:    noRetry,
			FromUpload: true,
		}
	} else {
		data = &JsonFileDownloadTaskData{
			Paths:      paths,
			NoRetry:    noRetry,
			FromUpload: true,
		}
	}

	task := s.taskManager.CreateTask(taskType, data)
	taskID := task.ID
	status := task.Status
	runFunc, err := s.buildTaskRunFunc(task)
	if err != nil {
		_ = os.RemoveAll(uploadDir)
		s.taskManager.SetTaskError(task.ID, err)
		log.Errorf("[tasks] Run function build failed task_id=%s type=%s error=%q", task.ID, task.Type, err.Error())
		s.writeError(w, http.StatusInternalServerError, "Failed to create task")
		return
	}
	if err := s.enqueueTask(task, cleanupUploadDirAfterTask(uploadDir, runFunc)); err != nil {
		// 入队被拒（关停窗口）：清理上传目录，回复 503，不给假成功。
		_ = os.RemoveAll(uploadDir)
		httpStatus := http.StatusServiceUnavailable
		if !errors.Is(err, ErrQueueClosed) {
			httpStatus = http.StatusInternalServerError
		}
		s.writeError(w, httpStatus, "Upload rejected during shutdown")
		return
	}

	s.writeJSON(w, http.StatusAccepted, NewSuccessResponse(map[string]interface{}{
		"message":    message,
		"task_id":    taskID,
		"status":     status,
		"file_count": len(paths),
		"no_retry":   noRetry,
	}))
}

func isMultipartRequest(r *http.Request) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && strings.EqualFold(mediaType, "multipart/form-data")
}

func parseMultipartNoRetry(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.FormValue("no_retry")), "true")
}

func cleanupUploadDirAfterTask(uploadDir string, task func(ctx context.Context, taskID string, reporter service.ProgressReporter) error) func(ctx context.Context, taskID string, reporter service.ProgressReporter) error {
	return func(ctx context.Context, taskID string, reporter service.ProgressReporter) (err error) {
		if uploadDir == "" {
			return task(ctx, taskID, reporter)
		}

		defer func() {
			_ = os.RemoveAll(uploadDir)
			if r := recover(); r != nil {
				log.Errorf("[upload] Task panic upload_dir=%q error=%q", logging.Path(uploadDir), fmt.Sprint(r))
				err = fmt.Errorf("task panicked: %v", r)
			}
		}()

		return task(ctx, taskID, reporter)
	}
}

func (s *Server) decodeOptionalBody(w http.ResponseWriter, r *http.Request, route string, dest interface{}) bool {
	if r == nil || r.Body == nil {
		return true
	}
	s.limitJSONBody(w, r, defaultJSONBodyLimit)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dest); err != nil {
		if errors.Is(err, io.EOF) {
			return true
		}
		if s.writeBodyTooLarge(w, err) {
			return false
		}
		log.Debugf("[download] Invalid request body route=%s error=%q", route, err.Error())
		s.writeError(w, http.StatusBadRequest, "Invalid request body")
		return false
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != nil {
		if errors.Is(err, io.EOF) {
			return true
		}
		if s.writeBodyTooLarge(w, err) {
			return false
		}
		log.Debugf("[download] Invalid request body route=%s error=%q", route, err.Error())
		s.writeError(w, http.StatusBadRequest, "Invalid request body")
		return false
	}
	log.Debugf("[download] Invalid request body route=%s error=%q", route, "multiple JSON values are not allowed")
	s.writeError(w, http.StatusBadRequest, "Invalid request body")
	return false
}

func (s *Server) saveUploadedJSONFiles(r *http.Request, uploadKind string) ([]string, string, error) {
	if err := r.ParseMultipartForm(maxUploadMemory); err != nil {
		return nil, "", err
	}
	defer r.MultipartForm.RemoveAll()

	files := r.MultipartForm.File["files"]
	if len(files) == 0 {
		return nil, "", fmt.Errorf("no files uploaded")
	}

	uploadParent := filepath.Join(s.appRootPath, "uploads", uploadKind)
	if err := os.MkdirAll(uploadParent, 0o755); err != nil {
		return nil, "", fmt.Errorf("failed to create upload directory: %w", err)
	}
	uploadDir, err := os.MkdirTemp(uploadParent, strconv.FormatInt(time.Now().UnixNano(), 10)+"-*")
	if err != nil {
		return nil, "", fmt.Errorf("failed to create upload directory: %w", err)
	}

	paths := make([]string, 0, len(files))
	usedNames := make(map[string]struct{}, len(files))
	for _, fileHeader := range files {
		name, err := validateUploadFile(fileHeader)
		if err != nil {
			return nil, uploadDir, err
		}

		dstPath := filepath.Join(uploadDir, uniqueUploadFileName(name, usedNames))
		if err := copyUploadedFile(fileHeader, dstPath); err != nil {
			return nil, uploadDir, err
		}
		paths = append(paths, dstPath)
	}

	return paths, uploadDir, nil
}

func validateUploadFile(fileHeader *multipart.FileHeader) (string, error) {
	if fileHeader.Size > maxUploadFileSize {
		return "", fmt.Errorf("uploaded file too large: %s exceeds %d bytes", fileHeader.Filename, maxUploadFileSize)
	}
	return validateUploadFileName(fileHeader.Filename)
}

func validateUploadFileName(fileName string) (string, error) {
	name := strings.TrimSpace(fileName)
	if name == "" {
		return "", fmt.Errorf("invalid file name")
	}
	if strings.ContainsAny(name, `/\<>:"|?*`) {
		return "", fmt.Errorf("invalid file name: %s", fileName)
	}

	ext := strings.ToLower(filepath.Ext(name))
	if ext == ".json" {
		return name, nil
	}
	return "", fmt.Errorf("unsupported file type: %s", fileName)
}

func uniqueUploadFileName(fileName string, used map[string]struct{}) string {
	key := strings.ToLower(fileName)
	if _, exists := used[key]; !exists {
		used[key] = struct{}{}
		return fileName
	}

	ext := filepath.Ext(fileName)
	base := strings.TrimSuffix(fileName, ext)
	for index := 2; ; index++ {
		candidate := fmt.Sprintf("%s-%d%s", base, index, ext)
		key := strings.ToLower(candidate)
		if _, exists := used[key]; !exists {
			used[key] = struct{}{}
			return candidate
		}
	}
}

func copyUploadedFile(fileHeader *multipart.FileHeader, dstPath string) error {
	src, err := fileHeader.Open()
	if err != nil {
		return fmt.Errorf("failed to open uploaded file %s: %w", fileHeader.Filename, err)
	}
	defer src.Close()

	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("failed to create upload file %s: %w", filepath.Base(dstPath), err)
	}
	defer dst.Close()

	if _, err := io.Copy(dst, src); err != nil {
		return fmt.Errorf("failed to save uploaded file %s: %w", fileHeader.Filename, err)
	}
	return nil
}

func normalizeBatchScreenNames(values []string) ([]string, error) {
	out := make([]string, len(values))
	for i, raw := range values {
		name := utils.NormalizeScreenName(strings.TrimSpace(raw))
		if !utils.IsValidScreenName(name) {
			return nil, fmt.Errorf("invalid screen name format: %s", raw)
		}
		out[i] = name
	}
	return out, nil
}

func validateBatchListIDs(values []StringUint64) ([]uint64, error) {
	listIDs := stringUint64SliceToUint64(values)
	for _, listID := range listIDs {
		if listID == 0 {
			return nil, fmt.Errorf("invalid list ID: must be greater than 0")
		}
	}
	return listIDs, nil
}

func parseScheduledListIDs(values []string) ([]StringUint64, error) {
	out := make([]StringUint64, 0, len(values))
	for i, raw := range values {
		text := strings.TrimSpace(raw)
		listID, err := strconv.ParseUint(text, 10, 64)
		if err != nil || listID == 0 {
			return nil, fmt.Errorf("lists[%d]: invalid list_id %q", i, raw)
		}
		out = append(out, StringUint64(listID))
	}
	return out, nil
}

func (s *Server) handleBatchDownload(w http.ResponseWriter, r *http.Request) {
	var req BatchDownloadTaskData
	if !s.decodeBodyWithLimit(w, r, rawContentBodyLimit, "download", false, &req) {
		return
	}
	if len(req.Users) == 0 && len(req.Lists) == 0 && len(req.FollowingNames) == 0 {
		s.writeError(w, http.StatusBadRequest, "At least one of users, lists, or following_names is required")
		return
	}

	users, err := normalizeBatchScreenNames(req.Users)
	if err != nil {
		log.Debugf("[download] Invalid batch targets route=batch_download field=users error=%q", err.Error())
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	followingNames, err := normalizeBatchScreenNames(req.FollowingNames)
	if err != nil {
		log.Debugf("[download] Invalid batch targets route=batch_download field=following_names error=%q", err.Error())
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	_, err = validateBatchListIDs(req.Lists)
	if err != nil {
		log.Debugf("[download] Invalid batch targets route=batch_download field=lists error=%q", err.Error())
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Users = users
	req.FollowingNames = followingNames

	taskID, status, ok := s.enqueueHTTPDownloadTask(w, TaskTypeBatchDownload, &req)
	if !ok {
		return
	}

	s.writeJSON(w, http.StatusAccepted, NewSuccessResponse(map[string]interface{}{
		"message":         "Batch download task queued",
		"task_id":         taskID,
		"status":          status,
		"users":           req.Users,
		"lists":           req.Lists,
		"following_names": req.FollowingNames,
		"user_count":      len(req.Users),
		"list_count":      len(req.Lists),
		"following_count": len(req.FollowingNames),
		"auto_follow":     req.AutoFollow,
		"follow_members":  req.FollowMembers,
		"skip_profile":    req.SkipProfile,
		"no_retry":        req.NoRetry,
	}))
}

func (s *Server) handleBatchMark(w http.ResponseWriter, r *http.Request) {
	var req BatchMarkDownloadedTaskData
	if !s.decodeBodyWithLimit(w, r, defaultJSONBodyLimit, "download", false, &req) {
		return
	}

	if len(req.Users) == 0 && len(req.Lists) == 0 && len(req.FollowingNames) == 0 {
		s.writeError(w, http.StatusBadRequest, "At least one of users, lists, or following_names is required")
		return
	}

	users, err := normalizeBatchScreenNames(req.Users)
	if err != nil {
		log.Debugf("[download] Invalid batch targets route=batch_mark field=users error=%q", err.Error())
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	followingNames, err := normalizeBatchScreenNames(req.FollowingNames)
	if err != nil {
		log.Debugf("[download] Invalid batch targets route=batch_mark field=following_names error=%q", err.Error())
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	_, err = validateBatchListIDs(req.Lists)
	if err != nil {
		log.Debugf("[download] Invalid batch targets route=batch_mark field=lists error=%q", err.Error())
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Users = users
	req.FollowingNames = followingNames

	taskID, status, ok := s.enqueueHTTPDownloadTask(w, TaskTypeMarkDownloaded, &req)
	if !ok {
		return
	}

	s.writeJSON(w, http.StatusAccepted, NewSuccessResponse(map[string]interface{}{
		"message":         "Batch mark downloaded task queued",
		"task_id":         taskID,
		"status":          status,
		"users":           req.Users,
		"lists":           req.Lists,
		"following_names": req.FollowingNames,
		"timestamp":       req.Timestamp,
	}))
}

// buildTaskRunFunc 根据 Task 的类型和数据构建对应的下载执行函数。
// 所有创建任务的 handler 和重试逻辑共用此方法，确保 DownloadOptions 和服务调用逻辑唯一。
func (s *Server) buildTaskRunFunc(task *Task) (func(ctx context.Context, taskID string, reporter service.ProgressReporter) error, error) {
	if task == nil {
		return nil, errors.New("task is nil")
	}

	switch task.Type {
	case TaskTypeUserDownload:
		data, ok := task.Data.(*UserDownloadTaskData)
		if !ok || data == nil {
			return nil, fmt.Errorf("invalid task data for user_download")
		}
		opts := data.downloadOptions()
		return func(ctx context.Context, taskID string, reporter service.ProgressReporter) error {
			return s.downloadService.UserDownload(ctx, taskID, data.ScreenName, opts, reporter)
		}, nil

	case TaskTypeListDownload:
		data, ok := task.Data.(*ListDownloadTaskData)
		if !ok || data == nil {
			return nil, fmt.Errorf("invalid task data for list_download")
		}
		listID := uint64(data.ListID)
		opts := data.downloadOptions()
		return func(ctx context.Context, taskID string, reporter service.ProgressReporter) error {
			return s.downloadService.ListDownload(ctx, taskID, listID, opts, reporter)
		}, nil

	case TaskTypeFollowingDownload:
		data, ok := task.Data.(*FollowingDownloadTaskData)
		if !ok || data == nil {
			return nil, fmt.Errorf("invalid task data for following_download")
		}
		opts := data.downloadOptions()
		return func(ctx context.Context, taskID string, reporter service.ProgressReporter) error {
			return s.downloadService.FollowingDownload(ctx, taskID, data.ScreenName, opts, reporter)
		}, nil

	case TaskTypeProfileDownload:
		data, ok := task.Data.(*ProfileDownloadTaskData)
		if !ok || data == nil {
			return nil, fmt.Errorf("invalid task data for profile_download")
		}
		return func(ctx context.Context, taskID string, reporter service.ProgressReporter) error {
			return s.downloadService.ProfileDownload(ctx, taskID, []string{data.ScreenName}, reporter)
		}, nil

	case TaskTypeMarkDownloaded:
		switch data := task.Data.(type) {
		case *MarkDownloadedTaskData:
			markTime := formatTaskMarkTime(data.Timestamp)
			return func(ctx context.Context, taskID string, reporter service.ProgressReporter) error {
				return s.downloadService.MarkDownloaded(ctx, taskID, []string{data.ScreenName}, nil, nil, markTime, reporter)
			}, nil
		case *FollowingMarkDownloadedTaskData:
			markTime := formatTaskMarkTime(data.Timestamp)
			return func(ctx context.Context, taskID string, reporter service.ProgressReporter) error {
				return s.downloadService.MarkDownloaded(ctx, taskID, nil, nil, []string{data.ScreenName}, markTime, reporter)
			}, nil
		case *ListMarkDownloadedTaskData:
			markTime := formatTaskMarkTime(data.Timestamp)
			listID := uint64(data.ListID)
			return func(ctx context.Context, taskID string, reporter service.ProgressReporter) error {
				return s.downloadService.MarkDownloaded(ctx, taskID, nil, []uint64{listID}, nil, markTime, reporter)
			}, nil
		case *BatchMarkDownloadedTaskData:
			markTime := formatTaskMarkTime(data.Timestamp)
			listIDs := stringUint64SliceToUint64(data.Lists)
			return func(ctx context.Context, taskID string, reporter service.ProgressReporter) error {
				return s.downloadService.MarkDownloaded(ctx, taskID, data.Users, listIDs, data.FollowingNames, markTime, reporter)
			}, nil
		default:
			return nil, fmt.Errorf("invalid task data for mark_downloaded")
		}

	case TaskTypeListProfile:
		data, ok := task.Data.(*ListProfileTaskData)
		if !ok || data == nil {
			return nil, fmt.Errorf("invalid task data for list_profile")
		}
		listID := uint64(data.ListID)
		return func(ctx context.Context, taskID string, reporter service.ProgressReporter) error {
			return s.downloadService.ListProfileDownload(ctx, taskID, listID, reporter)
		}, nil

	case TaskTypeBatchDownload:
		data, ok := task.Data.(*BatchDownloadTaskData)
		if !ok || data == nil {
			return nil, fmt.Errorf("invalid task data for batch_download")
		}
		listIDs := stringUint64SliceToUint64(data.Lists)
		opts := data.downloadOptions()
		return func(ctx context.Context, taskID string, reporter service.ProgressReporter) error {
			return s.downloadService.BatchDownload(ctx, taskID, data.Users, listIDs, data.FollowingNames, opts, reporter)
		}, nil

	case TaskTypeJsonFileDownload:
		data, ok := task.Data.(*JsonFileDownloadTaskData)
		if !ok || data == nil {
			return nil, fmt.Errorf("invalid task data for json_file_download")
		}
		return func(ctx context.Context, taskID string, reporter service.ProgressReporter) error {
			return s.downloadService.JsonFileDownload(ctx, taskID, data.Paths, data.NoRetry, reporter)
		}, nil

	case TaskTypeJsonFolderDownload:
		data, ok := task.Data.(*JsonFolderDownloadTaskData)
		if !ok || data == nil {
			return nil, fmt.Errorf("invalid task data for json_folder_download")
		}
		return func(ctx context.Context, taskID string, reporter service.ProgressReporter) error {
			return s.downloadService.JsonFolderDownload(ctx, taskID, data.Paths, data.NoRetry, reporter)
		}, nil

	case TaskTypeRetryAllFailed:
		// This is the sole payload-free system task. It still uses the same
		// mapper and queue admission path as every download task.
		if task.Data != nil {
			return nil, fmt.Errorf("invalid task data for retry_all_failed")
		}
		return func(ctx context.Context, taskID string, reporter service.ProgressReporter) error {
			return s.downloadService.RetryAllFailed(ctx, taskID, reporter)
		}, nil

	default:
		return nil, fmt.Errorf("unsupported task type: %s", task.Type)
	}
}

func (s *Server) handleRetryAllFailed(w http.ResponseWriter, _ *http.Request) {
	taskID, status, ok := s.enqueueHTTPDownloadTask(w, TaskTypeRetryAllFailed, nil)
	if !ok {
		return
	}

	s.writeJSON(w, http.StatusAccepted, NewSuccessResponse(map[string]interface{}{
		"message": "Retry all failed tweets task queued",
		"task_id": taskID,
		"status":  status,
	}))
}

func (s *Server) handleClearErrors(w http.ResponseWriter, r *http.Request) {
	if err := s.downloadService.ClearErrors(); err != nil {
		log.Errorf("[download] Error records clear failed error=%q", err.Error())
		s.writeError(w, http.StatusInternalServerError, "Failed to clear errors")
		return
	}
	s.writeJSON(w, http.StatusOK, NewSuccessResponse(map[string]interface{}{
		"message": "All error records cleared",
	}))
}

func (s *Server) handleErrors(w http.ResponseWriter, _ *http.Request) {
	if s.downloadService == nil {
		s.writeJSON(w, http.StatusOK, NewSuccessResponse(ErrorSummaryResponse{Regular: make(map[int]int)}))
		return
	}
	summary, err := s.downloadService.GetErrorSummary()
	if err != nil {
		log.Warnf("[errors] Read error summary failed error=%q", err.Error())
		s.writeJSON(w, http.StatusOK, NewSuccessResponse(ErrorSummaryResponse{Regular: make(map[int]int)}))
		return
	}

	resp := ErrorSummaryResponse{
		Regular:        summary.Regular,
		RegularDetails: s.errorEntityDetails(summary.Regular),
		JSON:           summary.JSON,
	}
	s.writeJSON(w, http.StatusOK, NewSuccessResponse(resp))
}

// errorEntityDetails 把失败计数映射成带实体名的明细。一次批量查询 user_entities
// 与 lst_entities，再批量取用户账号；查不到的实体保留 ID 和计数，界面仍能显示裸 ID。
// 失败记录的键是实体 ID，user_entities 与 lst_entities 的 ID 取自同一自增区间，
// 因此先命中 user_entities，未命中再按 lst_entities 处理。
func (s *Server) errorEntityDetails(regular map[int]int) []ErrorEntityDetail {
	if len(regular) == 0 {
		return nil
	}
	ids := make([]int, 0, len(regular))
	for id := range regular {
		ids = append(ids, id)
	}

	var userEntities map[int]*database.UserEntity
	var lstEntities map[int]*database.LstEntity
	if s.db != nil {
		if found, err := database.GetUserEntitiesByIDs(s.db, ids); err == nil {
			userEntities = found
		} else {
			log.Debugf("[errors] Batch user entity lookup failed error=%q", err.Error())
		}
		if len(userEntities) < len(ids) {
			missing := make([]int, 0, len(ids)-len(userEntities))
			for _, id := range ids {
				if _, ok := userEntities[id]; !ok {
					missing = append(missing, id)
				}
			}
			if found, err := database.GetLstEntitiesByIDs(s.db, missing); err == nil {
				lstEntities = found
			} else {
				log.Debugf("[errors] Batch list entity lookup failed error=%q", err.Error())
			}
		}
	}

	details := make([]ErrorEntityDetail, 0, len(ids))
	ownerIDs := make([]uint64, 0, len(userEntities))
	for id, failed := range regular {
		detail := ErrorEntityDetail{EntityID: id, Failed: failed}
		if ue, ok := userEntities[id]; ok && ue != nil {
			detail.Kind = "user"
			detail.Name = ue.Name
			detail.UserID = ue.UserId
			ownerIDs = append(ownerIDs, ue.UserId)
		} else if le, ok := lstEntities[id]; ok && le != nil {
			// 列表实体只带自己名字，归属信息来自 lsts 表。
			detail.Kind = "list"
			detail.Name = le.Name
		}
		details = append(details, detail)
	}

	if s.db != nil && len(ownerIDs) > 0 {
		owners, err := database.GetUsersByIds(s.db, ownerIDs)
		if err != nil {
			log.Debugf("[errors] Batch user lookup failed error=%q", err.Error())
		}
		for i := range details {
			if details[i].UserID == 0 {
				continue
			}
			if usr, ok := owners[details[i].UserID]; ok && usr != nil {
				details[i].ScreenName = usr.ScreenName
			}
		}
	}
	if s.db != nil && len(lstEntities) > 0 {
		listIDs := make([]uint64, 0, len(lstEntities))
		for _, le := range lstEntities {
			if le != nil && le.LstId >= 0 {
				listIDs = append(listIDs, uint64(le.LstId))
			}
		}
		lists, err := database.GetLstsByIDs(s.db, listIDs)
		if err != nil {
			log.Warnf("[download] Batch list name load failed error=%q", err.Error())
		} else {
			for i := range details {
				if details[i].Kind != "list" {
					continue
				}
				if le, ok := lstEntities[details[i].EntityID]; ok && le != nil && le.LstId >= 0 {
					if lst, ok := lists[uint64(le.LstId)]; ok && lst != nil && lst.Name != "" {
						details[i].ScreenName = lst.Name
					}
				}
			}
		}
	}

	sort.Slice(details, func(i, j int) bool {
		if details[i].Failed != details[j].Failed {
			return details[i].Failed > details[j].Failed
		}
		return details[i].EntityID < details[j].EntityID
	})
	return details
}

func (s *Server) queueStatusResponse() QueueStatusResponse {
	if s.downloadQueue == nil {
		return QueueStatusResponse{}
	}
	pending, active, detached := s.downloadQueue.Status()
	return QueueStatusResponse{
		QueueDepth:   pending + active + detached,
		ActiveJobs:   active,
		PendingJobs:  pending,
		DetachedJobs: detached,
	}
}

func (s *Server) handleQueueStatus(w http.ResponseWriter, _ *http.Request) {
	s.writeJSON(w, http.StatusOK, NewSuccessResponse(s.queueStatusResponse()))
}
