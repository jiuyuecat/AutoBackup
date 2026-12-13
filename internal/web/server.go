// Package web 提供 WebUI 的 HTTP 服务：状态快照、SSE 事件流、任务与运行历史
// API 以及静态前端资源。
//
// 该包只依赖 internal/config、internal/scheduler、internal/state 与内嵌的前端
// 产物，不装配应用生命周期；由 internal/app 在启动 HTTP 监听时把 Handler 挂到
// net/http.Server 上。
package web

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"autobackup/internal/config"
	"autobackup/internal/fsutil"
	"autobackup/internal/repairjob"
	"autobackup/internal/restorejob"
	"autobackup/internal/scheduler"
	"autobackup/internal/state"
	"autobackup/internal/util"
	webassets "autobackup/web"
)

// Options 是 Server 的构造参数。
type Options struct {
	// Bus 是共享状态来源；为 nil 时使用一个独立的空 Bus（便于预览与测试）。
	Bus *state.Bus
	// Assets 是前端文件根；为 nil 时使用编译进二进制的 web/dist。
	Assets fs.FS
	// Version 由 /api/version 返回，可为空。
	Version string
	// Store 提供任务、任务状态与运行历史；为 nil 时任务相关 API 返回 503。
	Store *config.Store
	// Sched 提供任务运行状态、手动入队与取消；为 nil 时运行/取消 API 返回 503。
	Sched *scheduler.Scheduler
	// Restore 提供版本浏览与恢复作业管理；为 nil 时恢复相关 API 返回 503。
	Restore *restorejob.Manager
	// Repair 提供校验/坏卷修复作业管理；为 nil 时修复相关 API 返回 503。
	Repair *repairjob.Manager
	// DataDir 是 {data-dir}，历史日志从这里读取 logs/*.log；为空时回退
	// Restore.DataDir()，两者都为空时 /api/logs 返回空结果。
	DataDir string
	// Listen 是实际监听地址，由 /api/system 展示。
	Listen string
	// StartedAt 是进程启动时间，用于计算 /api/system 的 uptime；
	// 零值表示未知，此时 uptime 为 0。
	StartedAt time.Time
}

// Server 持有状态总线、前端资源、版本信息与任务访问入口。
type Server struct {
	bus        *state.Bus
	assets     fs.FS
	version    string
	store      *config.Store
	sched      *scheduler.Scheduler
	restore    *restorejob.Manager
	repair     *repairjob.Manager
	dataDir    string
	listen     string
	startedAt  time.Time
	filesCache *filesCache

	metricsMu           sync.Mutex
	lastMetrics         fsutil.SystemCounters
	lastMetricsAt       time.Time
	lastCPUUsage        float64
	lastProcessCPUUsage float64
	lastNetworkRxSpeed  float64
	lastNetworkTxSpeed  float64

	systemMu        sync.Mutex
	systemLatest    *systemBody
	systemLatestAt  time.Time
	systemHistory   []systemHistoryPoint
	systemStartOnce sync.Once

	// SSE 快照缓存：ticker 每 500ms 触发一次，状态未变时复用上次序列化结果，
	// 避免对 4 份切片做无意义的深拷贝与 JSON 编码。snapData 一旦写入不再修改，
	// 可被多个订阅者共享。
	snapMu      sync.Mutex
	snapVersion uint64
	snapData    []byte
	snapValid   bool

	// SSE 订阅者登记表：CloseSSE 用它主动结束长连接，使 http.Server.Shutdown
	// 不必等到超时。sseShutdown 置位后新连接立即返回结束帧，避免关闭过程中
	// 又有连接挂住。
	sseMu       sync.Mutex
	sseClients  map[*sseClient]struct{}
	sseShutdown bool
}

// New 构造 Server；不会启动监听。
func New(opts Options) *Server {
	bus := opts.Bus
	if bus == nil {
		bus = state.New(0)
	}
	assets := opts.Assets
	if assets == nil {
		assets = webassets.Dist()
	}
	return &Server{
		bus:        bus,
		assets:     assets,
		version:    opts.Version,
		store:      opts.Store,
		sched:      opts.Sched,
		restore:    opts.Restore,
		repair:     opts.Repair,
		dataDir:    opts.DataDir,
		listen:     opts.Listen,
		startedAt:  opts.StartedAt,
		filesCache: newFilesCache(nil),
		sseClients: make(map[*sseClient]struct{}),
	}
}

// Handler 返回可直接挂到 http.Server 的路由处理器。
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(s.route)
}

// ServeHTTP 使 *Server 本身也能作为 http.Handler 使用。
//
// 关闭流程需要同时持有路由处理器与 CloseSSE；让 Server 直接实现 Handler，
// 调用方（internal/app）就能用同一个值启动监听并在 Shutdown 前断开 SSE。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.route(w, r)
}

func (s *Server) route(w http.ResponseWriter, r *http.Request) {
	if isMutatingAPIPath(r) && !sameOriginRequest(r) {
		writeError(w, r, http.StatusForbidden, "拒绝跨站请求")
		return
	}

	switch {
	case r.URL.Path == "/api/state":
		s.handleState(w, r)
	case r.URL.Path == "/api/notifications/clear":
		s.handleClearNotifications(w, r)
	case r.URL.Path == "/api/events":
		s.handleEvents(w, r)
	case r.URL.Path == "/api/version":
		s.handleVersion(w, r)
	case r.URL.Path == "/api/update/check":
		s.handleUpdateCheck(w, r)
	case r.URL.Path == "/api/update/apply":
		s.handleUpdateApply(w, r)
	case r.URL.Path == "/api/update/download":
		s.handleUpdateDownload(w, r)
	case r.URL.Path == "/api/system":
		s.handleSystem(w, r)
	case r.URL.Path == "/api/tasks":
		s.handleTasks(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/tasks/"):
		s.handleTaskPath(w, r)
	case r.URL.Path == "/api/restore/scan":
		s.restoreScan(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/restore/"):
		s.handleRestorePath(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/repair/"):
		s.handleRepairPath(w, r)
	case r.URL.Path == "/api/logs":
		s.handleLogs(w, r)
	case r.URL.Path == "/api/settings":
		s.handleSettings(w, r)
	case r.URL.Path == "/api/config/export":
		s.handleConfigExport(w, r)
	case r.URL.Path == "/api/config/import":
		s.handleConfigImport(w, r)
	case r.URL.Path == "/api/fs/list":
		s.handleFSList(w, r)
	case r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/"):
		writeError(w, r, http.StatusNotFound, "not found")
	default:
		s.handleStatic(w, r)
	}
}

// isMutatingAPIPath 判断请求是否是会改变状态的 API 调用；GET/HEAD/OPTIONS
// 保持只读，不参与同源校验，避免影响正常页面加载与 SSE。
func isMutatingAPIPath(r *http.Request) bool {
	if r.URL.Path != "/api" && !strings.HasPrefix(r.URL.Path, "/api/") {
		return false
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	default:
		return true
	}
}

// sameOriginRequest 用浏览器提供的同源信息阻止跨站写入请求。
//
// 判定顺序：Sec-Fetch-Site=cross-site 直接拒绝；Origin 优先，其次 Referer；
// 两者都不存在时视为非浏览器客户端（curl/脚本），保留可用。Origin/Referer
// 的 host 必须与请求 Host 完全一致。
func sameOriginRequest(r *http.Request) bool {
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
		return false
	}

	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		origin = strings.TrimSpace(r.Header.Get("Referer"))
	}
	if origin == "" {
		return true
	}
	if strings.EqualFold(origin, "null") {
		return false
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Host == "" {
		return false
	}
	return strings.EqualFold(parsed.Host, r.Host)
}

// logWebError 把 Web 层捕获的内部错误写入标准日志；Web 层没有注入 logger，
// 与历史日志读取失败的处理方式保持一致。
func logWebError(scope string, err error) {
	if err == nil {
		return
	}
	log.Printf("web: %s: %v", scope, err)
}

// isInternalError 判断错误是否更像服务端内部故障而不是客户端参数错误。
// 只用于决定响应状态与是否隐藏原始错误；无法识别的错误仍按客户端错误处理，
// 以保留恢复/修复引擎现有的中文校验提示。
//
// 判定优先使用类型标记（util.InternalError、500 的 statusError、上下文错误），
// 不再依赖错误文案。legacyInternalErrorText 只是兼容兜底：config、index、
// restorejob/validate.go 等包本批次不允许修改，仍会返回未标记的中文错误；
// 这些包接入 util.MarkInternal 后应删除兜底列表。
func isInternalError(err error) bool {
	if err == nil {
		return false
	}
	if util.IsInternal(err) {
		return true
	}
	var statusErr *statusError
	if errors.As(err, &statusErr) {
		return statusErr.status >= http.StatusInternalServerError
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if legacyInternalErrorText(err.Error()) {
		return true
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		// 用户提供的路径不存在/无权限仍按参数错误处理；其余文件系统错误
		//（磁盘 IO、句柄异常等）按内部错误处理，不把原始路径细节回给客户端。
		return !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, fs.ErrPermission)
	}
	return false
}

// legacyInternalErrorText 是尚未接入类型化标记的包的兼容兜底。新增代码不要
// 依赖文案匹配：在错误产生处用 util.MarkInternal 打标即可。
func legacyInternalErrorText(message string) bool {
	for _, marker := range []string{
		"缺少数据目录",
		"任务存储未配置",
		"读取任务",
		"检查备份状态失败",
		"管理器已停止",
		"打开索引库",
		"写入索引库",
		"读取索引库",
		"检查索引库",
		"读取版本",
		"读取备份目标目录失败",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

type errorBody struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

func methodNotAllowed(w http.ResponseWriter, r *http.Request, allow string) {
	w.Header().Set("Allow", allow)
	writeError(w, r, http.StatusMethodNotAllowed, "method not allowed")
}

func writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		// 本服务返回的都是固定结构，编码失败属于内部错误。
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}
