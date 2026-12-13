package api

import (
	"net/http"
	"path/filepath"

	"github.com/unkmonster/tmd/internal/config"
)

// DownloadContextResponse 下载页首屏就绪状态聚合。
// 未认证时只暴露布尔与版本，认证后才附带队列、并发与任务统计。
type DownloadContextResponse struct {
	Version                  string               `json:"version"`
	AuthEnabled              bool                 `json:"auth_enabled"`
	Authenticated            bool                 `json:"authenticated"`
	APIKeyConfigured         bool                 `json:"api_key_configured"`
	CookieConfigured         bool                 `json:"cookie_configured"`
	AdditionalCookieAccounts int                  `json:"additional_cookie_accounts"`
	ServerShuttingDown       bool                 `json:"server_shutting_down"`
	MaxDownloadRoutine       int                  `json:"max_download_routine,omitempty"`
	MaxUserFetchConcurrent   int                  `json:"max_user_fetch_concurrent,omitempty"`
	MaxFileNameLen           int                  `json:"max_file_name_len,omitempty"`
	DBReady                  bool                 `json:"db_ready"`
	Queue                    *QueueStatusResponse `json:"queue,omitempty"`
	TaskStats                *TaskStatsResponse   `json:"task_stats,omitempty"`
}

// handleDownloadContext 聚合下载页首屏需要的状态，避免前端依赖多个请求与 401 推断。
func (s *Server) handleDownloadContext(w http.ResponseWriter, r *http.Request) {
	s.configMu.RLock()
	apiKey := s.config.APIKey
	cookieConfigured := s.config.Cookie.AuthToken != ""
	maxDownloadRoutine := s.config.EffectiveMaxDownloadRoutine()
	maxUserFetchConcurrent := s.config.EffectiveMaxUserFetchConcurrent()
	maxFileNameLen := s.config.EffectiveMaxFileNameLen()
	s.configMu.RUnlock()

	token := extractRequestToken(r)

	resp := DownloadContextResponse{
		Version:          buildVersion(),
		AuthEnabled:      apiKey != "",
		APIKeyConfigured: apiKey != "",
		CookieConfigured: cookieConfigured,
		Authenticated:    isValidAuthToken(token, apiKey),
	}

	s.lifecycleMu.Lock()
	resp.ServerShuttingDown = s.shuttingDown
	s.lifecycleMu.Unlock()

	if !resp.Authenticated {
		s.writeJSON(w, http.StatusOK, NewSuccessResponse(resp))
		return
	}

	if cookies, err := config.ReadAdditionalCookies(s.additionalCookiesPath()); err == nil {
		resp.AdditionalCookieAccounts = len(cookies)
	}

	if s.downloadQueue != nil {
		q := s.queueStatusResponse()
		resp.Queue = &q
	}

	resp.MaxDownloadRoutine = maxDownloadRoutine
	resp.MaxUserFetchConcurrent = maxUserFetchConcurrent
	resp.MaxFileNameLen = maxFileNameLen

	if s.db != nil {
		resp.DBReady = s.db.Ping() == nil
	}

	if s.taskManager != nil {
		stats := s.taskManager.GetTaskStats()
		resp.TaskStats = &stats
	}

	s.writeJSON(w, http.StatusOK, NewSuccessResponse(resp))
}

func (s *Server) additionalCookiesPath() string {
	return filepath.Join(s.appRootPath, "additional_cookies.yaml")
}
