// Package app 负责装配各模块并管理进程生命周期。
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"autobackup/internal/backup/full"
	"autobackup/internal/backup/incr"
	"autobackup/internal/config"
	"autobackup/internal/fsutil"
	"autobackup/internal/logfile"
	"autobackup/internal/repairjob"
	"autobackup/internal/restorejob"
	"autobackup/internal/scheduler"
	"autobackup/internal/state"
	"autobackup/internal/version"
	"autobackup/internal/web"
)

// Options 是命令行传入的运行参数。
type Options struct {
	// DataDir 是数据目录，默认与可执行文件同级。
	DataDir string
	// Listen 非空时覆盖数据库中的 web.host/web.port。
	Listen string
	// Console 为 true 时把日志同时输出到标准输出；v1 不自动打开浏览器。
	// Windows 服务模式必须为 false，避免写无效控制台。
	Console bool
}

// Run 启动应用并阻塞到 ctx 取消或发生致命错误。
func Run(ctx context.Context, opts Options) error {
	startedAt := time.Now()
	if strings.TrimSpace(opts.DataDir) == "" {
		return errors.New("数据目录不能为空")
	}
	dataDir, err := filepath.Abs(opts.DataDir)
	if err != nil {
		return fmt.Errorf("解析数据目录 %q 失败: %w", opts.DataDir, err)
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return fmt.Errorf("创建数据目录 %q 失败: %w", dataDir, err)
	}

	lock, err := fsutil.NewLock(filepath.Join(dataDir, "backupd.lock"))
	if err != nil {
		return fmt.Errorf("准备单实例锁失败: %w", err)
	}
	defer func() { _ = lock.Close() }()
	if err := lock.Lock(); err != nil {
		if errors.Is(err, fsutil.ErrLocked) {
			return fmt.Errorf("数据目录 %q 已被另一个 AutoBackup 实例使用", dataDir)
		}
		return fmt.Errorf("获取单实例锁失败: %w", err)
	}

	store, err := config.Open(filepath.Join(dataDir, "backupd.db"))
	if err != nil {
		return fmt.Errorf("打开应用数据库失败: %w", err)
	}
	defer func() { _ = store.Close() }()

	settings, err := store.GetSettings(ctx)
	if err != nil {
		return fmt.Errorf("读取设置失败: %w", err)
	}
	bus := state.New(0)

	var console io.Writer
	consoleColor := false
	if opts.Console {
		console = os.Stdout
		// 只有标准输出直连终端时才启用颜色；重定向或服务模式保持纯文本。
		consoleColor = fsutil.EnableConsoleColor()
	}
	logger, err := logfile.Open(logfile.Options{
		Dir:          filepath.Join(dataDir, "logs"),
		Level:        settings[config.SettingLogLevel],
		Sink:         bus,
		Console:      console,
		ConsoleColor: consoleColor,
	})
	if err != nil {
		return fmt.Errorf("初始化日志失败: %w", err)
	}
	defer func() { _ = logger.Close() }()
	// 主 goroutine 的崩溃写入日志后再退出；logger.Close 会在 panic 展开时
	// 继续执行，保证日志尾部完整。
	defer func() {
		if rec := recover(); rec != nil {
			logger.Error("应用崩溃: %v\n%s", rec, debug.Stack())
			panic(rec)
		}
	}()

	logger.Info("AutoBackup %s 启动 | 程序运行目录 %s", version.Version, dataDir)
	if opts.Console {
		logger.Info("控制台日志已启用；按 Ctrl+C 停止服务")
	}
	// 在启动调度、引擎与 Web 服务前设置 GC 软上限，避免超大目录扫描时
	// 默认 GOGC 让堆在 live set 基础上翻倍增长。
	applyMemoryLimit(logger)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	engine := full.New(full.Options{
		Log:     logger,
		Bus:     bus,
		LockDir: filepath.Join(dataDir, "locks"),
	})
	pipeline := incr.New(incr.Options{
		IndexDir: filepath.Join(dataDir, "index"),
		LockDir:  filepath.Join(dataDir, "locks"),
		Log:      logger,
		Bus:      bus,
	})
	cleanupFullTasks(runCtx, store, engine, logger)
	reconcileIncrementalTasks(runCtx, store, dataDir, logger)
	runner := newBackupRunner(store, engine, pipeline, filepath.Join(dataDir, "index"),
		filepath.Join(dataDir, "locks"), logger, bus)
	sched := scheduler.New(scheduler.Options{
		Store:  store,
		Log:    logger,
		Runner: runner,
	})
	// 注入状态总线，使任务级暂停通过 active[].paused 暴露到 /api/state。
	sched.SetBus(bus)
	if err := sched.Start(runCtx); err != nil {
		return fmt.Errorf("启动调度器失败: %w", err)
	}

	// 恢复与校验/修复管理器互相检查活动任务；用闭包避免包之间循环依赖。
	// coordinator 是最终互斥点：两个管理器在提交时按任务登记作业类型，
	// 避免“查对方活动 + 入队”之间的竞态。
	coordinator := NewJobCoordinator()
	var repairMgr *repairjob.Manager
	restoreMgr := restorejob.New(restorejob.Options{
		DataDir: dataDir,
		Store:   store,
		Sched:   sched,
		Log:     logger,
		Bus:     bus,
		RepairActive: func(taskID string) bool {
			return repairMgr != nil && repairMgr.ActiveTask(taskID)
		},
		Coordinator: coordinator,
	})
	if err := restoreMgr.Start(runCtx); err != nil {
		cancel()
		sched.Wait()
		return fmt.Errorf("启动恢复管理器失败: %w", err)
	}

	repairMgr = repairjob.New(repairjob.Options{
		DataDir:       dataDir,
		Store:         store,
		Sched:         sched,
		Log:           logger,
		Bus:           bus,
		RestoreActive: restoreMgr.ActiveTask,
		Coordinator:   coordinator,
	})
	if err := repairMgr.Start(runCtx); err != nil {
		cancel()
		restoreMgr.Wait()
		sched.Wait()
		return fmt.Errorf("启动校验/修复管理器失败: %w", err)
	}

	// 空闲内存回收：三类作业（备份/恢复导出/校验修复）全部空闲时，把 Go
	// 预留的空闲堆还给 OS。只在“忙→闲”转换瞬间触发，不做定时轮询。
	monCtx, monCancel := context.WithCancel(runCtx)
	idleMon := startIdleMonitor(monCtx, logger, func() bool {
		return sched.Busy() || restoreMgr.Busy() || repairMgr.Busy()
	})
	defer func() {
		monCancel()
		idleMon.Wait()
	}()
	sched.SetIdleNotify(idleMon.Notify)
	restoreMgr.SetIdleNotify(idleMon.Notify)
	repairMgr.SetIdleNotify(idleMon.Notify)

	syncDone := make(chan struct{})
	go func() {
		defer close(syncDone)
		syncTaskViews(runCtx, store, sched, bus, logger)
	}()

	addr, err := listenAddress(opts.Listen, settings)
	if err != nil {
		cancel()
		repairMgr.Wait()
		restoreMgr.Wait()
		sched.Wait()
		<-syncDone
		return err
	}

	webServer := web.New(web.Options{
		Bus:       bus,
		Version:   version.Version,
		Store:     store,
		Sched:     sched,
		Restore:   restoreMgr,
		Repair:    repairMgr,
		DataDir:   dataDir,
		Listen:    addr,
		StartedAt: startedAt,
	})
	webServer.StartSystemSampling(runCtx)
	runErr := serveHTTP(runCtx, logger, webServer.Handler(), addr)

	// 先取消内部上下文，确保恢复/修复/调度/同步协程都退出后再返回，
	// 避免日志关闭后仍有协程写入。
	cancel()
	repairMgr.Wait()
	restoreMgr.Wait()
	sched.Wait()
	<-syncDone
	return runErr
}

// serveHTTP 启动 HTTP 监听并阻塞到 ctx 取消或监听失败。
func serveHTTP(ctx context.Context, logger *logfile.Logger, handler http.Handler, addr string) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()

	logger.Info("WebUI 已启动，请用浏览器访问: http://%s/", displayAddr(addr))
	if host, port, splitErr := net.SplitHostPort(addr); splitErr == nil &&
		(host == "" || host == "0.0.0.0" || host == "::") {
		if lanIP := localIPv4(); lanIP != "" {
			logger.Info("WebUI 监听所有网卡，局域网可直接访问 http://%s:%s/", lanIP, port)
		} else {
			logger.Info("WebUI 监听所有网卡，请用本机局域网 IP 加端口 %s 访问", port)
		}
	}

	select {
	case <-ctx.Done():
		logger.Info("收到退出信号，正在关闭 WebUI")
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Warn("WebUI 关闭超时，强制结束: %v", err)
			_ = srv.Close()
		}
		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("HTTP 服务启动失败（%s）: %w", addr, err)
	}
}

// syncTaskViews 周期性把任务配置、任务状态与调度器状态汇总为 UI 视图。
func syncTaskViews(ctx context.Context, store *config.Store, sched *scheduler.Scheduler, bus *state.Bus, logger *logfile.Logger) {
	sync := func() {
		tasks, err := store.ListTasks(ctx)
		if err != nil {
			if ctx.Err() == nil {
				logger.Warn("同步任务列表失败: %v", err)
			}
			return
		}
		// 一次读取全部任务状态，避免按任务查询造成 N+1；缺失的状态行按
		// 零值处理，与单任务 GetTaskState 的 ErrNotFound 兜底语义一致。
		states, err := store.ListTaskStates(ctx)
		if err != nil {
			if ctx.Err() == nil {
				logger.Warn("读取任务状态列表失败: %v", err)
			}
			return
		}
		views := make([]state.TaskView, 0, len(tasks))
		for _, task := range tasks {
			ts := states[task.ID]
			view := state.TaskView{
				ID:       task.ID,
				Name:     task.Name,
				Type:     task.Type,
				Schedule: task.Schedule,
				Source:   task.SourcePath,
				Status:   sched.Status(task.ID),
				LastRun:  formatLocalTime(ts.LastRun),
			}
			if next, ok := sched.NextRun(task.ID); ok {
				view.NextRun = formatDisplayTime(next)
			} else {
				view.NextRun = formatLocalTime(ts.NextRun)
			}
			if ts.LastElapsedMS > 0 {
				view.LastElapsed = formatElapsed(ts.LastElapsedMS)
			}
			views = append(views, view)
		}
		bus.SetTasks(views)
	}

	sync()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sync()
		}
	}
}

// idleReclaimDelay 是收到“作业结束”信号后等待状态落定的时间。作业结束时
// finish/run 可能仍在收尾（如发布状态、清理临时文件），立即判断容易误判，
// 稍等再检查 Busy() 更稳。做成变量便于测试缩短。
var idleReclaimDelay = 300 * time.Millisecond

// freeOSMemory 间接引用 debug.FreeOSMemory，测试可替换为计数函数。
var freeOSMemory = debug.FreeOSMemory

// idleMonitor 在全部作业结束的“忙→闲”时刻把空闲堆归还操作系统。
//
// 只有作业结束路径会 Notify，且单 goroutine 串行处理：收到信号后等待
// idleReclaimDelay，合并等待期间到达的其余信号，再检查一次 Busy()，全闲
// 才回收内存。因此同一批并发作业结束只会触发一次回收，忙时不会触发；
// 不做定时轮询，避免空闲时白耗 CPU。
type idleMonitor struct {
	log    *logfile.Logger // 可为 nil
	busy   func() bool
	signal chan struct{}
	done   chan struct{}
}

// startIdleMonitor 启动空闲回收协程；返回的监控器在 ctx 取消后退出。
func startIdleMonitor(ctx context.Context, log *logfile.Logger, busy func() bool) *idleMonitor {
	m := &idleMonitor{
		log:    log,
		busy:   busy,
		signal: make(chan struct{}, 1),
		done:   make(chan struct{}),
	}
	go m.run(ctx)
	return m
}

// Notify 非阻塞地报告“有作业结束”。各作业组件在收尾处调用。
func (m *idleMonitor) Notify() {
	select {
	case m.signal <- struct{}{}:
	default:
	}
}

// Wait 等待监控协程退出。
func (m *idleMonitor) Wait() {
	<-m.done
}

func (m *idleMonitor) run(ctx context.Context) {
	defer close(m.done)
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.signal:
		}

		// 等待收尾落定；期间到达的信号属于同一批结束事件，合并处理。
		timer := time.NewTimer(idleReclaimDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		for {
			select {
			case <-m.signal:
				continue
			default:
			}
			break
		}

		// 忙时不回收，也不保留状态：最后一个作业结束时它会再发信号。
		if m.busy() {
			continue
		}
		reclaimIdleMemory(m.log)
	}
}

// reclaimIdleMemory 调用 FreeOSMemory 并记录堆变化。FreeOSMemory 可能耗时
// 几十到几百毫秒，但这里已在独立协程中，不阻塞任何作业完成路径。
func reclaimIdleMemory(log *logfile.Logger) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	freeOSMemory()
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)
	if log == nil {
		return
	}
	log.Info("全部作业已空闲，归还空闲内存给操作系统：HeapAlloc %.1f MiB → %.1f MiB，耗时 %s",
		float64(before.HeapAlloc)/(1024*1024),
		float64(after.HeapAlloc)/(1024*1024),
		elapsed.Round(time.Millisecond))
}

// memoryLimitEnv 是可选环境变量，值为正整数字节数，用于设置 Go 运行时 GC
// 软内存上限（debug.SetMemoryLimit）。未设置或无效时保持 Go 默认行为。
//
// 跨平台约束：Go 标准库没有读取物理内存总量的 API，Windows 需要 syscall，
// 而本项目禁止业务层出现平台分支。因此这里不做“物理内存百分比”自动推算，
// 只接受用户显式给出的字节数；这既避免了平台相关代码，也避免在容器/共享
// 主机上按宿主机内存误设上限。
const memoryLimitEnv = "AUTOBACKUP_MEM_LIMIT"

// applyMemoryLimit 按环境变量设置 GC 软内存上限；无效值只告警，不阻断启动。
func applyMemoryLimit(logger *logfile.Logger) {
	raw := strings.TrimSpace(os.Getenv(memoryLimitEnv))
	if raw == "" {
		return
	}
	limit, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || limit <= 0 {
		logger.Warn("环境变量 %s=%q 无效（需为正整数字节数），保持 Go 默认 GC 内存上限", memoryLimitEnv, raw)
		return
	}
	debug.SetMemoryLimit(limit)
	logger.Info("GC 内存上限设为 %d MiB（%s）", limit/(1024*1024), memoryLimitEnv)
}

// listenAddress 返回监听地址：命令行 --listen 优先，否则用 web.host/web.port。
func listenAddress(override string, settings map[string]string) (string, error) {
	if override != "" {
		return override, nil
	}
	host := strings.TrimSpace(settings[config.SettingWebHost])
	if host == "" {
		host = config.SettingDefault(config.SettingWebHost)
	}
	port := strings.TrimSpace(settings[config.SettingWebPort])
	if port == "" {
		port = config.SettingDefault(config.SettingWebPort)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("设置中的 %s %q 无效", config.SettingWebPort, port)
	}
	return net.JoinHostPort(host, port), nil
}

// displayAddr 把通配监听地址换成便于点击的本地地址。
func displayAddr(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::", "[::]":
		host = "::1"
	}
	return net.JoinHostPort(host, port)
}

func formatLocalTime(value string) string {
	if value == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return value
	}
	return formatDisplayTime(t)
}

// formatDisplayTime 按参考实现的界面格式输出本地时间：月日不补零、小时不补零、
// 分钟两位补零，例如 2026.12.8 3:05。
func formatDisplayTime(t time.Time) string {
	t = t.Local()
	return fmt.Sprintf("%d.%d.%d %d:%02d", t.Year(), int(t.Month()), t.Day(), t.Hour(), t.Minute())
}

func formatElapsed(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	if d >= time.Minute {
		return fmt.Sprintf("%.1fm", d.Minutes())
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}
