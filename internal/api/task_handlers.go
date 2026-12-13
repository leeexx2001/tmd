package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	tasksQueryDefaultPageSize = 20
	tasksQueryMaxPageSize     = 200
	batchTaskMaxIDs           = 100
)

// TasksQueryResponse 服务端过滤分页后的任务列表。
type TasksQueryResponse struct {
	Items      []*Task `json:"items"`
	Total      int     `json:"total"`
	Page       int     `json:"page"`
	PageSize   int     `json:"pageSize"`
	TotalPages int     `json:"totalPages"`
}

// BatchTaskRequest 批量任务操作请求。
type BatchTaskRequest struct {
	TaskIDs []string `json:"task_ids"`
}

// BatchTaskItemResult 单条任务的操作结果。
type BatchTaskItemResult struct {
	TaskID    string `json:"task_id"`
	OK        bool   `json:"ok"`
	Code      string `json:"code,omitempty"`
	NewTaskID string `json:"new_task_id,omitempty"`
}

// BatchTaskResponse 批量任务操作响应。
type BatchTaskResponse struct {
	Succeeded int                   `json:"succeeded"`
	Failed    int                   `json:"failed"`
	Results   []BatchTaskItemResult `json:"results"`
}

func (s *Server) handleTasks(w http.ResponseWriter, _ *http.Request) {
	tasks := s.taskManager.GetAllTasks()
	s.writeJSON(w, http.StatusOK, NewSuccessResponse(TaskListResponse{
		Tasks: tasks,
	}))
}

func (s *Server) handleTaskStats(w http.ResponseWriter, _ *http.Request) {
	stats := s.taskManager.GetTaskStats()
	s.writeJSON(w, http.StatusOK, NewSuccessResponse(stats))
}

func (s *Server) handleGetTask(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("task_id")

	task, ok := s.taskManager.GetTask(taskID)
	if !ok {
		s.writeError(w, http.StatusNotFound, "Task not found")
		return
	}

	s.writeJSON(w, http.StatusOK, NewSuccessResponse(task))
}

func (s *Server) handleCancelTask(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("task_id")

	switch s.taskManager.CancelTask(taskID) {
	case CancelTaskResultCancelled:
		s.downloadQueue.Wakeup()
		s.writeJSON(w, http.StatusOK, NewSuccessResponse(map[string]interface{}{
			"message": "Task cancelled",
		}))
	case CancelTaskResultNotFound:
		s.writeError(w, http.StatusNotFound, "Task not found")
	case CancelTaskResultNotCancellable:
		s.writeError(w, http.StatusConflict, "Task cannot be cancelled (not in queued or running status)")
	default:
		s.writeError(w, http.StatusInternalServerError, "Failed to cancel task")
	}
}

func (s *Server) handleCancelQueuedTasks(w http.ResponseWriter, _ *http.Request) {
	count := s.taskManager.CancelQueuedTasks()
	if count > 0 {
		s.downloadQueue.Wakeup()
	}
	s.writeJSON(w, http.StatusOK, NewSuccessResponse(map[string]interface{}{
		"message":         fmt.Sprintf("%d queued task(s) cancelled", count),
		"cancelled_count": count,
	}))
}

func (s *Server) handleDeleteTask(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("task_id")

	switch s.taskManager.DeleteTask(taskID) {
	case DeleteTaskResultDeleted:
		s.writeJSON(w, http.StatusOK, NewSuccessResponse(map[string]interface{}{
			"message": "Task deleted",
		}))
	case DeleteTaskResultNotFound:
		s.writeError(w, http.StatusNotFound, "Task not found")
	case DeleteTaskResultNotDeletable:
		s.writeError(w, http.StatusConflict, "Task cannot be deleted (not in a terminal status)")
	default:
		s.writeError(w, http.StatusInternalServerError, "Failed to delete task")
	}
}

func (s *Server) handleRetryTask(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("task_id")

	newTaskID, code := s.retryTask(taskID)
	if code != "" {
		s.writeRetryTaskError(w, code)
		return
	}

	status := TaskStatusQueued
	if task, ok := s.taskManager.GetTask(newTaskID); ok {
		status = task.Status
	}
	s.writeJSON(w, http.StatusAccepted, NewSuccessResponse(map[string]interface{}{
		"message":     "Task retried",
		"task_id":     newTaskID,
		"status":      status,
		"original_id": taskID,
	}))
}

// writeRetryTaskError 把 retryTask 的失败码映射为 HTTP 状态与错误文案。
func (s *Server) writeRetryTaskError(w http.ResponseWriter, code string) {
	switch code {
	case "not_found":
		s.writeError(w, http.StatusNotFound, "Task not found")
	case "not_retryable":
		s.writeError(w, http.StatusConflict, "Task cannot be retried (not in failed or cancelled status)")
	case "not_retryable_upload":
		s.writeError(w, http.StatusConflict, "Uploaded task cannot be retried (uploaded files are no longer available)")
	case "invalid_task":
		s.writeError(w, http.StatusBadRequest, "Invalid task type")
	case "queue_closed":
		s.writeError(w, http.StatusServiceUnavailable, "Task rejected during shutdown")
	default:
		s.writeError(w, http.StatusInternalServerError, "Failed to retry task")
	}
}

// handleTasksQuery 提供任务列表的服务端过滤、搜索、排序与分页。
func (s *Server) handleTasksQuery(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()

	statuses, ok := parseTaskStatusFilter(query.Get("status"))
	if !ok {
		s.writeError(w, http.StatusBadRequest, "Invalid status filter")
		return
	}
	types, ok := parseTaskTypeFilter(query.Get("type"))
	if !ok {
		s.writeError(w, http.StatusBadRequest, "Invalid type filter")
		return
	}
	stages, ok := parseTaskStageFilter(query.Get("stage"))
	if !ok {
		s.writeError(w, http.StatusBadRequest, "Invalid stage filter")
		return
	}

	page := parseIntQuery(query.Get("page"), 1)
	if page < 1 {
		page = 1
	}
	pageSize := parseIntQuery(query.Get("pageSize"), tasksQueryDefaultPageSize)
	if pageSize < 1 {
		pageSize = tasksQueryDefaultPageSize
	}
	if pageSize > tasksQueryMaxPageSize {
		pageSize = tasksQueryMaxPageSize
	}

	keyword := strings.ToLower(strings.TrimSpace(query.Get("q")))
	tasks := s.taskManager.GetAllTasks()

	filtered := make([]*Task, 0, len(tasks))
	for _, task := range tasks {
		if len(statuses) > 0 {
			if _, ok := statuses[task.Status]; !ok {
				continue
			}
		}
		if len(types) > 0 {
			if _, ok := types[task.Type]; !ok {
				continue
			}
		}
		if len(stages) > 0 {
			stage := ""
			if task.Progress != nil {
				stage = task.Progress.Stage
			}
			if _, ok := stages[stage]; !ok {
				continue
			}
		}
		if keyword != "" && !taskMatchesKeyword(task, keyword) {
			continue
		}
		filtered = append(filtered, task)
	}

	sortBy := strings.ToLower(strings.TrimSpace(query.Get("sortBy")))
	if !isTaskSortField(sortBy) {
		sortBy = "created_at"
	}
	asc := strings.EqualFold(strings.TrimSpace(query.Get("sortOrder")), "asc")
	sortTasks(filtered, sortBy, asc)

	total := len(filtered)
	totalPages := 0
	if total > 0 {
		totalPages = (total + pageSize - 1) / pageSize
	}
	start := (page - 1) * pageSize
	if start > total {
		start = total
	}
	end := start + pageSize
	if end > total {
		end = total
	}

	s.writeJSON(w, http.StatusOK, NewSuccessResponse(TasksQueryResponse{
		Items:      filtered[start:end],
		Total:      total,
		Page:       page,
		PageSize:   pageSize,
		TotalPages: totalPages,
	}))
}

func parseIntQuery(raw string, fallback int) int {
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return value
}

func parseCSVFilter[T ~string](raw string, valid map[T]struct{}, lower bool) (map[T]struct{}, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, true
	}
	result := make(map[T]struct{})
	for _, part := range strings.Split(raw, ",") {
		s := strings.TrimSpace(part)
		if s == "" {
			continue
		}
		if lower {
			s = strings.ToLower(s)
		}
		value := T(s)
		if _, ok := valid[value]; !ok {
			return nil, false
		}
		result[value] = struct{}{}
	}
	return result, true
}

func parseTaskStatusFilter(raw string) (map[TaskStatus]struct{}, bool) {
	return parseCSVFilter(raw, validTaskStatuses, false)
}

// parseTaskStageFilter 按进度阶段过滤。阶段来自 TaskProgress.Stage，只有运行中的
// 任务会持续更新；排队任务没有阶段，因此不会命中任何具体阶段。
func parseTaskStageFilter(raw string) (map[string]struct{}, bool) {
	valid := make(map[string]struct{}, len(taskStages))
	for _, stage := range taskStages {
		valid[string(stage)] = struct{}{}
	}
	return parseCSVFilter(raw, valid, true)
}

func parseTaskTypeFilter(raw string) (map[TaskType]struct{}, bool) {
	return parseCSVFilter(raw, validTaskTypes, false)
}

func isTaskSortField(field string) bool {
	switch field {
	case "created_at", "ended_at", "started_at", "status", "type":
		return true
	default:
		return false
	}
}

func sortTasks(tasks []*Task, sortBy string, asc bool) {
	less := func(a, b *Task) bool {
		switch sortBy {
		case "ended_at":
			return timePtrBefore(a.EndedAt, b.EndedAt, asc)
		case "started_at":
			return timePtrBefore(a.StartedAt, b.StartedAt, asc)
		case "status":
			if a.Status == b.Status {
				return createdAtLess(a, b, asc)
			}
			if asc {
				return a.Status < b.Status
			}
			return a.Status > b.Status
		case "type":
			if a.Type == b.Type {
				return createdAtLess(a, b, asc)
			}
			if asc {
				return a.Type < b.Type
			}
			return a.Type > b.Type
		default:
			return createdAtLess(a, b, asc)
		}
	}
	sort.SliceStable(tasks, func(i, j int) bool { return less(tasks[i], tasks[j]) })
}

func createdAtLess(a, b *Task, asc bool) bool {
	if asc {
		return a.CreatedAt.Before(b.CreatedAt)
	}
	return a.CreatedAt.After(b.CreatedAt)
}

func timePtrBefore(a, b *time.Time, asc bool) bool {
	var at, bt time.Time
	if a != nil {
		at = *a
	}
	if b != nil {
		bt = *b
	}
	switch {
	case at.IsZero() && bt.IsZero():
		return false
	case at.IsZero():
		return !asc
	case bt.IsZero():
		return asc
	}
	if asc {
		return at.Before(bt)
	}
	return at.After(bt)
}

func taskMatchesKeyword(task *Task, keyword string) bool {
	if strings.Contains(strings.ToLower(task.ID), keyword) {
		return true
	}
	if strings.Contains(strings.ToLower(task.Error), keyword) {
		return true
	}
	if task.Result != nil && strings.Contains(strings.ToLower(task.Result.Message), keyword) {
		return true
	}
	if task.Data == nil {
		return false
	}
	encoded, err := json.Marshal(task.Data)
	if err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(string(encoded)), keyword)
}

// handleBatchTask 对一批任务执行 cancel/retry/delete，逐条返回结果。
func (s *Server) handleBatchTask(w http.ResponseWriter, r *http.Request) {
	// 路由以静态路径注册（避免与 /tasks/{task_id}/... 的模式冲突），动作从路径尾段取。
	action := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/tasks/batch/"), "/")
	switch action {
	case "cancel", "retry", "delete":
	default:
		s.writeError(w, http.StatusNotFound, "Unknown batch action")
		return
	}

	var req BatchTaskRequest
	if !s.decodeBodyWithLimit(w, r, defaultJSONBodyLimit, "tasks", false, &req) {
		return
	}
	if len(req.TaskIDs) == 0 {
		s.writeError(w, http.StatusBadRequest, "task_ids is required")
		return
	}
	if len(req.TaskIDs) > batchTaskMaxIDs {
		s.writeError(w, http.StatusBadRequest, "Too many task_ids (max 100)")
		return
	}

	resp := BatchTaskResponse{Results: make([]BatchTaskItemResult, 0, len(req.TaskIDs))}
	wakeup := false
	for _, taskID := range req.TaskIDs {
		item := BatchTaskItemResult{TaskID: taskID}
		switch action {
		case "cancel":
			switch s.taskManager.CancelTask(taskID) {
			case CancelTaskResultCancelled:
				item.OK = true
				wakeup = true
			case CancelTaskResultNotFound:
				item.Code = "not_found"
			default:
				item.Code = "not_cancellable"
			}
		case "delete":
			switch s.taskManager.DeleteTask(taskID) {
			case DeleteTaskResultDeleted:
				item.OK = true
			case DeleteTaskResultNotFound:
				item.Code = "not_found"
			default:
				item.Code = "not_deletable"
			}
		case "retry":
			newTaskID, code := s.retryTask(taskID)
			if code == "" {
				item.OK = true
				item.NewTaskID = newTaskID
			} else {
				item.Code = code
			}
		}
		if item.OK {
			resp.Succeeded++
		} else {
			resp.Failed++
		}
		resp.Results = append(resp.Results, item)
	}

	if wakeup && s.downloadQueue != nil {
		s.downloadQueue.Wakeup()
	}

	s.writeJSON(w, http.StatusOK, NewSuccessResponse(resp))
}

// retryTask 重建并重试一条失败/取消的任务，返回新任务 ID 或失败码。
func (s *Server) retryTask(taskID string) (string, string) {
	original, ok := s.taskManager.GetTask(taskID)
	if !ok {
		return "", "not_found"
	}
	if original.Status != TaskStatusFailed && original.Status != TaskStatusCancelled {
		return "", "not_retryable"
	}
	if d, ok := original.Data.(*JsonFileDownloadTaskData); ok && d.FromUpload {
		return "", "not_retryable_upload"
	}
	if d, ok := original.Data.(*JsonFolderDownloadTaskData); ok && d.FromUpload {
		return "", "not_retryable_upload"
	}

	runFunc, err := s.buildTaskRunFunc(original)
	if err != nil {
		log.Errorf("[tasks] Run function build failed task_id=%s type=%s error=%q", original.ID, original.Type, err.Error())
		return "", "invalid_task"
	}

	newTask, result := s.taskManager.RetryTask(taskID)
	switch result {
	case RetryTaskResultSuccess:
		if err := s.enqueueTask(newTask, runFunc); err != nil {
			if errors.Is(err, ErrQueueClosed) {
				return "", "queue_closed"
			}
			return "", "enqueue_failed"
		}
		return newTask.ID, ""
	case RetryTaskResultNotFound:
		return "", "not_found"
	case RetryTaskResultNotRetryable:
		return "", "not_retryable"
	default:
		return "", "retry_failed"
	}
}
