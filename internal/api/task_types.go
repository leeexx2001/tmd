package api

import (
	"context"
	"time"
)

// TaskStatus 任务状态
type TaskStatus string

const (
	TaskStatusQueued    TaskStatus = "queued"
	TaskStatusRunning   TaskStatus = "running"
	TaskStatusCompleted TaskStatus = "completed"
	TaskStatusFailed    TaskStatus = "failed"
	TaskStatusCancelled TaskStatus = "cancelled"
)

var validTaskStatuses = map[TaskStatus]struct{}{
	TaskStatusQueued:    {},
	TaskStatusRunning:   {},
	TaskStatusCompleted: {},
	TaskStatusFailed:    {},
	TaskStatusCancelled: {},
}

type CancelTaskResult string

const (
	CancelTaskResultCancelled      CancelTaskResult = "cancelled"
	CancelTaskResultNotFound       CancelTaskResult = "not_found"
	CancelTaskResultNotCancellable CancelTaskResult = "not_cancellable"
)

type DeleteTaskResult string

const (
	DeleteTaskResultDeleted      DeleteTaskResult = "deleted"
	DeleteTaskResultNotFound     DeleteTaskResult = "not_found"
	DeleteTaskResultNotDeletable DeleteTaskResult = "not_deletable"
)

type RetryTaskResult string

const (
	RetryTaskResultSuccess      RetryTaskResult = "success"
	RetryTaskResultNotFound     RetryTaskResult = "not_found"
	RetryTaskResultNotRetryable RetryTaskResult = "not_retryable"
)

// TaskType 任务类型
type TaskType string

const (
	TaskTypeUserDownload       TaskType = "user_download"
	TaskTypeListDownload       TaskType = "list_download"
	TaskTypeFollowingDownload  TaskType = "following_download"
	TaskTypeProfileDownload    TaskType = "profile_download"
	TaskTypeMarkDownloaded     TaskType = "mark_downloaded"
	TaskTypeJsonFileDownload   TaskType = "json_file_download"
	TaskTypeJsonFolderDownload TaskType = "json_folder_download"
	TaskTypeBatchDownload      TaskType = "batch_download"
	TaskTypeListProfile        TaskType = "list_profile"
	TaskTypeRetryAllFailed     TaskType = "retry_all_failed"
)

var validTaskTypes = map[TaskType]struct{}{
	TaskTypeUserDownload:       {},
	TaskTypeListDownload:       {},
	TaskTypeFollowingDownload:  {},
	TaskTypeProfileDownload:    {},
	TaskTypeMarkDownloaded:     {},
	TaskTypeJsonFileDownload:   {},
	TaskTypeJsonFolderDownload: {},
	TaskTypeBatchDownload:      {},
	TaskTypeListProfile:        {},
	TaskTypeRetryAllFailed:     {},
}

// TaskCreateOptions contains metadata that must exist before a task's first
// snapshot and SSE publication. It intentionally excludes mutable lifecycle
// fields, which remain owned by TaskManager.
type TaskCreateOptions struct {
	EntryID string
}

// Task 任务
type Task struct {
	ID        string             `json:"task_id"`
	EntryID   string             `json:"entry_id,omitempty"`
	Type      TaskType           `json:"type"`
	Status    TaskStatus         `json:"status"`
	Data      interface{}        `json:"data"`
	Progress  *TaskProgress      `json:"progress,omitempty"`
	Result    *TaskResult        `json:"result,omitempty"`
	Error     string             `json:"error,omitempty"`
	CreatedAt time.Time          `json:"created_at"`
	StartedAt *time.Time         `json:"started_at,omitempty"`
	EndedAt   *time.Time         `json:"ended_at,omitempty"`
	Ctx       context.Context    `json:"-"`
	Cancel    context.CancelFunc `json:"-"`
}

// TaskStage 是 TaskProgress.Stage 的取值集合。
// 前端台账按阶段过滤的可选值由 /tasks/query 的 stage 参数白名单决定，两者共用本表。
type TaskStage string

const (
	TaskStageSyncing        TaskStage = "syncing"
	TaskStageResolving      TaskStage = "resolving"
	TaskStageDownloading    TaskStage = "downloading"
	TaskStageRetrying       TaskStage = "retrying"
	TaskStageProfile        TaskStage = "profile"
	TaskStageProfileWarning TaskStage = "profile_warning"
	TaskStageMarking        TaskStage = "marking"
	TaskStageCompleted      TaskStage = "completed"
)

// taskStages 是阶段白名单的唯一来源：parseTaskStageFilter 校验 /tasks/query?stage=。
var taskStages = []TaskStage{
	TaskStageSyncing,
	TaskStageResolving,
	TaskStageDownloading,
	TaskStageRetrying,
	TaskStageProfile,
	TaskStageProfileWarning,
	TaskStageMarking,
	TaskStageCompleted,
}

// TaskProgress 任务进度
type TaskProgress struct {
	Stage     string `json:"stage"` // 取值见 TaskStage
	Total     int    `json:"total"`
	Completed int    `json:"completed"`
	Failed    int    `json:"failed"`
	Current   string `json:"current"` // 当前处理的用户/列表
}

// TaskResult 任务结果
type TaskMainResult struct {
	Downloaded int `json:"downloaded,omitempty"`
	Failed     int `json:"failed,omitempty"`
}

type TaskProfileResult struct {
	Downloaded int `json:"downloaded,omitempty"`
	Failed     int `json:"failed,omitempty"`
	Versioned  int `json:"versioned,omitempty"` // 版本化（旧文件已备份到 .versions）
}

type TaskResult struct {
	Main          *TaskMainResult    `json:"main,omitempty"`
	Profile       *TaskProfileResult `json:"profile,omitempty"`
	Message       string             `json:"message,omitempty"`
	FailedDetails []string           `json:"failed_details,omitempty"`
}

// maxTaskFailedDetails 限制任务结果里保留的失败明细条数，避免响应与 SSE 帧膨胀。
const maxTaskFailedDetails = 50

func taskTypeName(t TaskType) string {
	switch t {
	case TaskTypeUserDownload:
		return "User Download"
	case TaskTypeListDownload:
		return "List Download"
	case TaskTypeFollowingDownload:
		return "Following Download"
	case TaskTypeProfileDownload:
		return "Profile Download"
	case TaskTypeMarkDownloaded:
		return "Mark Downloaded"
	case TaskTypeJsonFileDownload:
		return "JSON File Download"
	case TaskTypeJsonFolderDownload:
		return "Folder Download"
	case TaskTypeBatchDownload:
		return "Batch Download"
	case TaskTypeListProfile:
		return "List Profile"
	case TaskTypeRetryAllFailed:
		return "Retry All Failed"
	default:
		return string(t)
	}
}
