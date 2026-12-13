package api

import (
	"errors"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/unkmonster/tmd/internal/bot"
	"github.com/unkmonster/tmd/internal/consolelog"
)

const botLogResubscribeDelay = 100 * time.Millisecond

// BotRuntime 返回供 bot 适配器使用的窄运行时契约。
func (s *Server) BotRuntime() bot.Runtime {
	return &botRuntime{server: s}
}

type botRuntime struct {
	server *Server
}

func (r *botRuntime) StartDownload(req bot.Request) (bot.TaskSnapshot, error) {
	if r.server == nil || r.server.taskManager == nil {
		return bot.TaskSnapshot{}, errors.New("task manager not available")
	}
	flags := DownloadFlags{
		AutoFollow:    req.Flags.AutoFollow,
		FollowMembers: req.Flags.FollowMembers,
		SkipProfile:   req.Flags.SkipProfile,
		NoRetry:       req.Flags.NoRetry,
	}
	var task *Task
	switch req.Kind {
	case bot.KindList:
		task = r.server.taskManager.CreateTask(TaskTypeListDownload, NewListDownloadTask(req.ListID, flags))
	case bot.KindFollowing:
		task = r.server.taskManager.CreateTask(TaskTypeFollowingDownload, NewFollowingDownloadTask(req.Target, flags))
	default:
		task = r.server.taskManager.CreateTask(TaskTypeUserDownload, NewUserDownloadTask(req.Target, flags))
	}

	initialSnap := taskToBotSnapshot(task)
	if err := r.server.EnqueueTask(task); err != nil {
		// 入队失败的任务必须落为 failed，避免长期停留在 queued 状态。
		r.server.taskManager.SetTaskError(task.ID, err)
		if updated, ok := r.server.taskManager.GetTask(task.ID); ok {
			return taskToBotSnapshot(updated), err
		}
		initialSnap.Status = bot.TaskStatusFailed
		initialSnap.Error = err.Error()
		return initialSnap, err
	}
	if snap, ok := r.GetTask(task.ID); ok {
		return snap, nil
	}
	return initialSnap, nil
}

func (r *botRuntime) GetTask(taskID string) (bot.TaskSnapshot, bool) {
	if r.server == nil || r.server.taskManager == nil {
		return bot.TaskSnapshot{}, false
	}
	task, ok := r.server.taskManager.GetTask(taskID)
	if !ok || task == nil {
		return bot.TaskSnapshot{}, false
	}
	return taskToBotSnapshot(task), true
}

func (r *botRuntime) ListTasks() []bot.TaskSnapshot {
	if r.server == nil || r.server.taskManager == nil {
		return nil
	}
	tasks := r.server.taskManager.GetAllTasks()
	out := make([]bot.TaskSnapshot, 0, len(tasks))
	for _, t := range tasks {
		if t == nil {
			continue
		}
		out = append(out, taskToBotSnapshot(t))
	}
	return out
}

func (r *botRuntime) CancelTask(taskID string) bot.CancelResult {
	if r.server == nil || r.server.taskManager == nil {
		return bot.CancelResultNotFound
	}
	res := r.server.taskManager.CancelTask(taskID)
	if res == CancelTaskResultCancelled && r.server.downloadQueue != nil {
		// 取消排队中任务后唤醒调度器，避免空等下一轮周期检查。
		r.server.downloadQueue.Wakeup()
	}
	switch res {
	case CancelTaskResultCancelled:
		return bot.CancelResultCancelled
	case CancelTaskResultNotCancellable:
		return bot.CancelResultNotCancellable
	default:
		return bot.CancelResultNotFound
	}
}

func (r *botRuntime) TaskStats() bot.TaskStats {
	if r.server == nil || r.server.taskManager == nil {
		return bot.TaskStats{}
	}
	stats := r.server.taskManager.GetTaskStats()
	return bot.TaskStats{
		Queued:    stats.Queued,
		Running:   stats.Running,
		Completed: stats.Completed,
		Failed:    stats.Failed,
		Cancelled: stats.Cancelled,
		Total:     stats.Total,
	}
}

func (r *botRuntime) WatchTasks(stopCh <-chan struct{}, wg *sync.WaitGroup, fn func([]bot.TaskSnapshot)) {
	if r.server == nil || r.server.eventBus == nil || fn == nil || wg == nil {
		return
	}
	runBotEventLoop(r.server.eventBus, stopCh, wg, func(evt SSEEvent) {
		tasks, ok := evt.Data.([]*Task)
		if !ok {
			return
		}
		snaps := make([]bot.TaskSnapshot, 0, len(tasks))
		for _, t := range tasks {
			if t == nil {
				continue
			}
			snaps = append(snaps, taskToBotSnapshot(t))
		}
		fn(snaps)
	})
}

func (r *botRuntime) WatchLogAlerts(stopCh <-chan struct{}, wg *sync.WaitGroup, fn func(line string)) {
	if r.server == nil || r.server.logHub == nil || fn == nil || wg == nil {
		return
	}
	runBotLogLoop(r.server.logHub, stopCh, wg, fn)
}

func taskToBotSnapshot(task *Task) bot.TaskSnapshot {
	snap := bot.TaskSnapshot{
		ID:     task.ID,
		Type:   string(task.Type),
		Status: bot.TaskStatus(task.Status),
		Error:  task.Error,
	}
	if task.Progress != nil {
		snap.Progress = &bot.TaskProgress{
			Completed: task.Progress.Completed,
			Total:     task.Progress.Total,
			Failed:    task.Progress.Failed,
		}
	}
	if task.Result != nil && task.Result.Main != nil {
		snap.Summary = &bot.TaskSummary{
			Downloaded: task.Result.Main.Downloaded,
			Failed:     task.Result.Main.Failed,
		}
	}
	return snap
}

func runBotEventLoop(eb *EventBus, stopCh <-chan struct{}, wg *sync.WaitGroup, fn func(evt SSEEvent)) {
	// 在启动协程前完成订阅，避免调用方紧接着发布事件时因调度延迟漏收首批消息。
	ch, unsub := eb.Subscribe()
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer unsub()
		for {
			select {
			case <-stopCh:
				return
			case evt, ok := <-ch:
				if !ok {
					return
				}
				if evt.Event != "tasks" {
					continue
				}
				fn(evt)
			}
		}
	}()
}

func runBotLogLoop(lh *consolelog.Hub, stopCh <-chan struct{}, wg *sync.WaitGroup, fn func(line string)) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		var lastLog time.Time
		for {
			ch, unsubscribe := lh.Subscribe()
			closedUnexpectedly := false
			for !closedUnexpectedly {
				select {
				case <-stopCh:
					unsubscribe()
					return
				case line, ok := <-ch:
					if !ok {
						closedUnexpectedly = true
						continue
					}
					if !isBotAlertLogLine(line) {
						continue
					}
					now := time.Now()
					if now.Sub(lastLog) < time.Second {
						continue
					}
					lastLog = now
					fn(line)
				}
			}
			unsubscribe()
			if lh.Closed() {
				return
			}
			log.Warn("[bot] Log alert subscription overflowed; resubscribing")
			timer := time.NewTimer(botLogResubscribeDelay)
			select {
			case <-stopCh:
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
}

func isBotAlertLogLine(line string) bool {
	level := parseLogLevel(line)
	return level == "error" || level == "fatal"
}
