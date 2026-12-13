# 项目架构

> 本文档面向开发者，描述项目分层、调用关系与开发约定。普通用户请读 [readme.md](../readme.md)。

## 主干调用关系

```text
main.go
  ├─ 读取配置 / 环境变量 / 日志 / 数据库 / Twitter 客户端
  ├─ CLI 模式 -> internal/cli
  └─ Server 模式 -> internal/api

internal/cli / internal/api
  └─ 统一调用 internal/service.DownloadService

internal/api ◀──(实现 bot.Runtime 注入)── internal/bot/*

internal/service
  └─ 编排 downloading / downloader / twitter / database / path
```

整体上采用“入口层 + 应用服务层 + 业务层 + 基础设施层”的结构。核心复用点是 **`internal/service`**：CLI 和 API Server 共用同一套下载编排逻辑，Bot 交互引擎通过 `internal/bot.Runtime` 接口接入控制面而不反向依赖 `internal/api`。

`internal/api` 的 HTTP 路由集中在 `server.go`，除下载、任务与配置端点外，还提供下载页聚合端点 `GET /api/v1/download/context`、任务服务端查询 `GET /api/v1/tasks/query` 与批量任务操作 `POST /api/v1/tasks/batch/{cancel,retry,delete}`；任务结果 `TaskResult` 带可选 `failed_details`（最多 50 条失败明细）。

## 完整分层图

```
┌─────────────────────────────────────────────────────────────┐
│  main.go (应用入口层)                                         │
│  - 预解析全局参数                                             │
│  - 初始化配置、日志、数据库、Twitter 客户端                      │
│  - 模式选择：Server / CLI                                    │
└──────────┬──────────────────────────────────────────────────┘
           │
┌──────────▼──────────────────────────────────────────────────┐
│  internal/config (配置层)                                    │
│  - config.go / defaults: 配置结构、默认值、环境变量覆盖、校验   │
└──────────┬──────────────────────────────────────────────────┘
           │
┌──────────▼───────────────────┐  ┌─────────────────────▼─────────────────────────┐
│  internal/twitter            │  │  internal/database                            │
│  (Twitter API 客户端层)       │  │  (数据持久化层，测试同目录共置)                 │
│                              │  │                                               │
│  - client.go / api.go        │  │  - connect/sqlite/schema/errors               │
│  - user/tweet/list/timeline  │  │  - sqlite_schema/sqlite_migration              │
│  - batch_login.go: 多账号     │  │  - model/query/helpers/timestamps             │
│                              │  │  - user/lst/user_entity/lst_entity            │
│                              │  │  - user_link/user_sync/entity_location         │
│                              │  │  - entity_removal_journal/path_validation      │
│                              │  │  - tx/manager                                 │
└──────────┬───────────────────┘  └────────────────────────┬──────────────────────┘
           │                                               │
           └────────────────┬──────────────────────────────┘
                            │
          ┌─────────────────▼───────────────────────────┐
          │  internal/service (应用服务编排层)            │
          │                                             │
          │  - interfaces.go: DownloadService 接口       │
          │  - download_service.go: 统一下载/补档/重试    │
          │    与错误摘要查询入口                          │
          │  - deps.go: 依赖注入与构造                     │
          │  - progress.go: 进度上报                      │
          └─────────────────┬───────────────────────────┘
                            │
          ┌─────────────────┼───────────────────────────┐
          │                 │                           │
┌─────────▼────────┐   ┌────▼───────────┐     ┌─────────▼─────────┐
│  internal/api    │   │  internal/cli  │     │  internal/path    │
│  (Server 层)     │   │  (CLI 层)       │     │  (路径解析与建目)   │
│                  │   │                │     │                   │
│  - server.go     │   │  - args.go     │     │  - store.go       │
│  - bot_runtime.go│   │  - executor.go │     └───────────────────┘
│  - download_*    │   └────────────────┘
│  - context/task_*│
│  - download_queue│   ┌───────────────────────────────────────────┐
│  - progress / sse│   │  internal/bot (Bot 运行时与交互/推送引擎)   │
│  - db/config/    │   │  - bot.go / runtime.go / commands.go       │
│    cookie/log_*  │   │  - interactive.go / push.go / format.go / tracker.go                  │
│  - scheduler_*   │   │  - format.go / tracker.go                  │
│  - event_bus.go  │   │  - telegram/discord/feishu/wechat/gotify/pushover │
└────────┬─────────┘   └───────────────────────────────────────────┘
         │
         ▼
┌─────────────────────────────────────────────────────────────┐
│  internal/downloading (业务流程层)                           │
│                                                             │
│  - batch_any.go / batch_download.go                         │
│  - tweet_download.go / user_sync.go / list_sync.go          │
│  - list_download.go / json_file_download.go / json_folder_download.go │
│  - mark_downloaded.go / retry.go / dumper.go                │
│  - entity.go / types.go / tweet_json_converter.go           │
│  - 负责抓取、同步实体、组织批量下载、失败重试                       │
├─────────────────────────────────────────────────────────────┤
│  internal/downloading/profile (Profile 业务子包)             │
│  - downloader.go / storage.go / types.go                    │
│  - 负责头像、横幅、简介、profile.json 与版本备份                  │
└──────────┬──────────────────────────────────────────────────┘
           │
┌──────────▼──────────────────────────────────────────────────┐
│  internal/entity (实体生命周期与存储管理层)                    │
│  - interface.go / lifecycle.go / user.go / list.go          │
│  - storage.go / sync.go / operation_lock.go / errors.go     │
├─────────────────────────────────────────────────────────────┤
│  internal/downloader (通用下载与原子写入设施)                  │
│  - downloader.go / stall_reader.go / file_writer.go / version_manager.go │
├─────────────────────────────────────────────────────────────┤
│  internal/naming (命名服务)                                  │
│  - base.go / tweet_naming.go / user_naming.go / list_naming.go │
├─────────────────────────────────────────────────────────────┤
│  internal/scheduler (定时任务调度器)                          │
│  - scheduler.go / types.go                                  │
├─────────────────────────────────────────────────────────────┤
│  internal/consolelog (控制台日志捕获与 SSE 中心)               │
│  - hub.go                                                   │
├─────────────────────────────────────────────────────────────┤
│  internal/logging (日志初始化、脱敏与 lumberjack 轮转)         │
├─────────────────────────────────────────────────────────────┤
│  internal/utils (跨包基础工具)                               │
│  - fs.go / http.go / algo.go / time_range.go / recovery.go  │
│  - user.go / twitter_media.go                               │
└─────────────────────────────────────────────────────────────┘
```

## 核心设计原则

| 原则 | 实现 |
| --- | --- |
| **Service 复用** | CLI 和 API 统一走 `DownloadService`，共用同一套下载编排逻辑 |
| **依赖方向受控** | `internal/arch_test.go` 通过 AST 检查边界，禁止低层包反向依赖高层包、`internal/bot/*` 导入 `internal/api` |
| **入口与业务分离** | `internal/cli` / `internal/api` 只负责参数、HTTP、任务编排和响应 |
| **业务与下载器分离** | `internal/downloading` 负责下载流程与媒体提取，`internal/downloader` 负责 HTTP 下载、原子落盘与版本管理 |
| **数据库集中管理** | SQLite schema、迁移、查询与实体位置索引集中在 `internal/database`，其余业务包不直调 `db`/`tx` SQL 方法 |
| **任务异步化** | Server 模式通过 `TaskManager`、`DownloadQueue`、`EventBus` 与 SSE 推进长任务 |
| **增量与重试** | 基于数据库和 `.data/errors.json` 做增量抓取与失败重试 |
| **跨入口一致性** | 用户下载、列表下载、关注下载、JSON 导入、Profile 下载都通过 service 层统一暴露 |

---

## Service 层架构

`internal/service` 承担应用服务编排职责，将核心下载、补档、标记与错误摘要查询逻辑统一收口在 `DownloadService` 接口之后。

### 职责边界

| 职责 | 实现 |
|------|------|
| **统一业务逻辑** | CLI 和 API 共享同一套下载实现 |
| **简化 CLI 层** | CLI 只负责参数解析和调用 Service |
| **简化 API 层** | API 只负责 HTTP 路由、鉴权、任务入队与 SSE 推送 |
| **便于测试** | Service 接口易于 Mock 和单元测试 |

### DownloadService 接口

```go
type DownloadService interface {
	UserDownload(ctx context.Context, taskID string, screenName string, opts DownloadOptions, reporter ProgressReporter) error

	ListDownload(ctx context.Context, taskID string, listID uint64, opts DownloadOptions, reporter ProgressReporter) error

	FollowingDownload(ctx context.Context, taskID string, screenName string, opts DownloadOptions, reporter ProgressReporter) error

	ProfileDownload(ctx context.Context, taskID string, screenNames []string, reporter ProgressReporter) error

	ListProfileDownload(ctx context.Context, taskID string, listID uint64, reporter ProgressReporter) error

	MarkDownloaded(ctx context.Context, taskID string, screenNames []string, listIDs []uint64, followingNames []string, markTime *string, reporter ProgressReporter) error

	// JsonFileDownload 从第三方工具导出的 JSON 文件下载推文媒体，并按需保存推文 .json/.txt 元数据。
	JsonFileDownload(ctx context.Context, taskID string, paths []string, noRetry bool, reporter ProgressReporter) error

	// JsonFolderDownload 从TMD生成的.loongtweet文件夹下载推文媒体
	JsonFolderDownload(ctx context.Context, taskID string, paths []string, noRetry bool, reporter ProgressReporter) error

	BatchDownload(ctx context.Context, taskID string, screenNames []string, listIDs []uint64, followingNames []string, opts DownloadOptions, reporter ProgressReporter) error

	// RetryAllFailed 重试所有历史失败推文（普通下载和 JSON 导入）
	RetryAllFailed(ctx context.Context, taskID string, reporter ProgressReporter) error

	// GetErrorSummary 在服务持锁保护下读取当前持久化的失败推文摘要。
	GetErrorSummary() (ErrorSummary, error)

	// ClearErrors 清除所有失败推文记录
	ClearErrors() error
}
```

### 调用关系

```
┌─────────────┐     ┌─────────────────┐     ┌─────────────────┐
│   CLI 层    │────▶│  DownloadService│────▶│  downloading包   │
│  executor   │     │  (业务编排)      │     │  (具体实现)      │
└─────────────┘     └─────────────────┘     └─────────────────┘
                           ▲
┌─────────────┐            │
│   API 层    │────────────┘
│  handlers   │
└─────────────┘
```

## 开发指南

### 项目目录结构

```
tmd/
├── main.go                        # 应用入口（命令行解析、模式选择）
├── start-server.bat               # Windows Server 模式启动脚本
├── internal/
│   ├── api/                       # API Server 模块（web/download 单主题）
│   ├── cli/                       # CLI 命令模块
│   ├── config/                    # 配置管理
│   ├── service/                   # Service 层（核心业务编排）
│   ├── database/                  # 数据持久化层
│   ├── downloading/               # 核心下载逻辑
│   ├── downloader/                # 通用下载基础设施
│   ├── twitter/                   # Twitter API 客户端
│   ├── bot/                       # Bot 通知（telegram/discord/feishu/gotify/pushover/wechat）
│   ├── naming/                    # 命名服务
│   ├── entity/                    # 数据实体层
│   ├── path/                      # 路径管理
│   ├── scheduler/                 # 定时任务调度器
│   ├── consolelog/                # 控制台日志捕获与分发
│   ├── logging/                   # 日志基础设施（rotation / sanitize / lumberjack hook）
│   └── utils/                     # 工具函数
├── doc/                           # 详细文档
├── tools/                         # 工具脚本（tmd-db-migrate、convert_db_to_legacy.py、Tampermonkey脚本）
├── .github/workflows/             # CI/CD 配置
├── go.mod                         # Go 模块定义
├── go.sum                         # 依赖校验和
├── Dockerfile                     # Docker 镜像构建
├── docker-compose.yml             # Docker Compose 部署
├── readme.md                      # 用户手册
├── AGENTS.md                      # 协作与编码规则
├── LICENSE                        # GPL-3.0 许可证
└── .gitignore                     # Git 忽略规则
```

### Web 前端

`internal/api/web/download/` 是唯一前端，通过 `//go:embed web/*` 嵌入二进制，零构建、无前端依赖，固定为八个文件：

- `index.html`：外壳（顶栏、六个标签与六个 `section.view`）
- `app.js`：路由与视图生命周期、单一 `I18N` 字典、明暗主题、下载视图、SSE、认证与共享原语
- `overview.js` / `data.js` / `schedules.js` / `logs.js` / `config.js`：各视图模块
- `styles.css`：CSS 变量 token（`:root` 与 `html[data-resolved="dark"]` 两套）与组件样式

路由是真实路径：`/` 总览、`/tasks` 下载、`/data` 数据、`/schedules` 计划、`/logs` 日志、`/system` 系统。`server.go` 把六条路径都交给 `handleWeb`，前端按 `location.pathname` 挂载视图。

视图通过 `TMD.views.register(id, { mount })` 注册生命周期钩子：`mount` 返回 `{ refresh, onShow, onHide, canLeave, destroy }`，`activateView` 在切换视图、语言变更或停机时调度 `onHide` / `onShow` / 懒重挂载以释放轮询和 SSE。模块通过 `window.TMD` 协作：`TMD.t` 与 `TMD.i18n.add` 管理双语文案（`zh-CN` / `en` 键集合完全对等），`TMD.api`（含 `get`/`post`/`put`/`patch`/`del`/`upload`/`fetchBlob`）复用超时控制与 401 续期，`TMD.bindPager` / `TMD.bindDialog` / `TMD.errToast` / `TMD.setBusy` 与任务展示操作（`statusPill` / `progressOf` / `shortId` / `shortTarget` / `cancelTask` / `retryTask`）由壳层统一提供。语言存于 `localStorage.tmd.lang`，主题取 `light|auto|dark` 存于 `localStorage.tmd.theme`，由 `<head>` 内联脚本在首帧前写入 `data-theme` / `data-resolved`。

### Bot 命令层

`internal/bot` 通过 `bot.Runtime` 接口（由 `internal/api/bot_runtime.go` 实现并注入）访问任务与系统控制面，所有 `internal/bot` 及平台子包（`telegram` / `discord` / `feishu` / `wechat` / `gotify` / `pushover`）均不导入 `internal/api`：

- `internal/bot/runtime.go` / `commands.go` / `format.go`：`Runtime` 接口、`ParseDownloadCommand`、统一文本渲染与命令回复文案；`KindFromString` 与 `NewDownloadRequest` 供 Discord 结构化选项复用。
- `internal/bot/interactive.go` / `push.go` / `tracker.go`：`InteractiveCore` 与 `PushCore` 封装命令授权、频率限制、去重与生命周期，`TaskTracker` 按会话跟踪任务并在终态一次性 `Drain` 通知。
- 平台子包仅保留网络协议、Webhook 验签和消息收发。

### 测试与架构防回归守卫

测试按包同目录共置（`internal/database`、`internal/downloading` 等），HTTP 处理器契约测试集中在 `internal/api/contract_gaps_test.go`。架构与前端约束由以下自动化测试强制执行：

- `internal/arch_test.go`：`TestArchitecturePackageBoundaries` 验证非测试包不导入 `"testing"`、不存在独立 `internal/database/test` 目录及各层禁止的跨包导入；`TestNoRawSQLOutsideDatabase` 通过 AST 校验非 `internal/database` 生产代码不直接调用 `db`/`tx` SQL 方法。
- `internal/api/frontend_invariants_test.go`：`TestWebFrontendFileSet` 锁定八文件集合；`TestWebFrontendCSSTokens` 校验明暗主题 token 对齐、零未定义 CSS 变量及主题块外零硬编码颜色；`TestWebFrontendI18nParity` 校验 `node --check` 语法与 `zh-CN`/`en` 字典键全量对等及 HTML `data-i18n*` 完整性。

```bash
# 运行完整测试（含竞态检测）
go test -race -count=1 ./...

# 运行架构边界与前端不变量测试
go test -v ./internal -run TestArchitecture
go test -v ./internal/api -run TestWebFrontend

# JS 语法检查
node --check internal/api/web/download/*.js
```

### 静态检查

除测试外，三项静态检查必须零输出：

```bash
go vet ./...
staticcheck ./...            # go install honnef.co/go/tools/cmd/staticcheck@latest
deadcode -test ./...         # go install golang.org/x/tools/cmd/deadcode@latest
```

`go vet` 覆盖全部包；`staticcheck` 报告无条件临界区、无效格式等缺陷；`deadcode` 报告从 main 与测试都不可达的函数，出现输出即表示存在死代码。

### 代码风格

本项目遵循以下编码规范：

- **Go 标准**: 遵循 [Effective Go](https://go.dev/doc/effective_go) 和官方风格指南
- **格式化**: 使用 `gofmt` 格式化代码（IDE 自动格式化）
- **编码准则**: 参考 [AGENTS.md](../AGENTS.md) 中的协作与编码规则
- **设计原则**:
  - 简单优先：只写解决问题所需的最少代码
  - 外科手术式修改：只改必须改的内容
  - 接口隔离：小接口设计，便于 Mock 和测试
  - 分层解耦：清晰的层次结构，避免循环依赖

### 关键设计模式

| 模式 | 应用位置 | 说明 |
|------|---------|------|
| **依赖注入** | `service/deps.go` | 通过构造函数注入依赖，支持测试 Mock |
| **策略模式** | `downloader/downloader.go` | 小文件 Buffer / 大文件流式两种策略 |
| **观察者模式** | `api/sse_tasks.go` | SSE 推送任务状态更新 |
| **观察者模式** | `consolelog/hub.go` + `api/sse_logs.go` | SSE 推送实时日志流 |
| **工厂模式** | `naming/` | TweetNaming / UserNaming / ListNaming 工厂 |
| **工厂函数** | `database/connect.go` | 统一建库、迁移与校验入口（每次调用新建连接，非单例） |
| **调度器模式** | `scheduler/scheduler.go` | interval/daily 两种调度策略 |

### CI/CD 流程

项目配置了两个 GitHub Actions 工作流（`.github/workflows/`）：

- **`ci.yml`**：在 `push`（`master` 分支）和 `pull_request` 时运行 `go build ./...`、`go vet ./...`、`go test -race -count=1 ./...`、`staticcheck ./...`、`deadcode -test ./...` 与 `node --check internal/api/web/download/*.js`。
- **`release.yml`**：在推送 `v*` 标签或手动触发（`workflow_dispatch`）时运行 `verify`（Go 版本一致性检查、`go test -race -count=1 ./...`、`go vet ./...`、`node --check`），随后执行 6 平台（Windows / Linux / macOS × amd64 / arm64）交叉构建、多架构 Docker 镜像（`linux/amd64` + `linux/arm64`）发布至 GHCR 与 Docker Hub，并生成校验和与 GitHub Release。

### 独立工具

| 工具 | 位置 | 用途 |
|------|------|------|
| **tmd-db-migrate** | `tools/tmd-db-migrate.py` | 跨平台数据库路径迁移：下载目录从 Windows 迁移到 Linux 等场景时重写 `foo.db` 中的 `parent_dir` 路径 |
| **convert_db_to_legacy.py** | `tools/convert_db_to_legacy.py` | 将新格式数据库转换为旧格式的辅助脚本 |
