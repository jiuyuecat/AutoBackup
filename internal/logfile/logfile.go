// Package logfile 实现 AutoBackup 的文件日志。
//
// 文件名、头部/尾部与正文格式见 docs/DEVELOPMENT.md 第 13 节。
// 文件名的小时/分钟补零规则以参考实现 reference/autobackup/core/filelog.py
// （now.strftime("%H%M")）为准：两者都两位补零，月、日不补零。
// 参考实现不处理同一分钟内的文件名冲突（会覆盖已有文件）；这里按文档追加 _2、_3。
//
// 日志级别由 log.level 控制（trace/debug/info/warn/error），低于阈值的内容
// 既不写文件也不送 Sink。文件按行立即写入，不使用 bufio 缓存，保证崩溃时
// 已输出的日志不丢失。
package logfile

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Sink 接收日志副本，供内存环形缓冲与 SSE 推送使用。
// 由使用方实现（state.Bus 提供 AddLog），logfile 不反向依赖 state。
type Sink interface {
	AddLog(timeStr, level, msg string)
}

// Options 是 Open 的配置。
type Options struct {
	// Dir 是日志目录（调用方传 data-dir/logs），不存在时自动创建。
	Dir string
	// Level 是最低日志级别：trace/debug/info/warn/error；空或未知值回退 info。
	Level string
	// Now 是可注入的时钟，nil 表示 time.Now。
	Now func() time.Time
	// Sink 可为 nil；非 nil 时每条通过过滤的日志都会送入。
	Sink Sink
	// Console 非 nil 时把通过过滤的日志同时写到该 Writer（通常为 os.Stdout），
	// 让双击运行的终端能看到启动与运行状态；服务模式应传 nil。
	Console io.Writer
	// ConsoleColor 为 true 时给控制台整行加 ANSI 级别颜色；只影响 Console，
	// 文件与 Sink 保持原格式。调用方应先确认目标确实是支持 ANSI 的终端
	// （见 fsutil.EnableConsoleColor），重定向输出时应为 false。
	ConsoleColor bool
}

// 级别阈值，值越大越严重。
const (
	levelTrace = iota
	levelDebug
	levelInfo
	levelWarn
	levelError
)

// levelNames 用于 Sink（与 /api/state、参考实现的 SharedState 一致，小写）。
var levelNames = [...]string{"trace", "debug", "info", "warn", "error"}

// levelLabels 用于日志文件正文（参考实现使用大写级别名）。
var levelLabels = [...]string{"TRACE", "DEBUG", "INFO", "WARN", "ERROR"}

// levelColors 是控制台整行着色用的 ANSI 前缀，下标与级别阈值一一对应。
var levelColors = [...]string{
	"\x1b[90m", // trace：灰色
	"\x1b[90m", // debug：灰色
	"\x1b[36m", // info：青色
	"\x1b[33m", // warn：黄色
	"\x1b[31m", // error：红色
}

// ansiReset 在着色行末尾关闭颜色，避免污染后续终端输出。
const ansiReset = "\x1b[0m"

const (
	timeLayout = "15:04:05"
	headLayout = "2006-01-02 15:04:05"
	// maxSameMinuteFiles 限制同分钟冲突后缀的尝试次数，避免异常目录下死循环。
	maxSameMinuteFiles = 1000
)

// Logger 是进程级文件日志。所有方法并发安全，Close 幂等。
type Logger struct {
	mu      sync.Mutex
	file    *os.File
	now     func() time.Time
	min     int
	sink    Sink
	console io.Writer
	color   bool
	closed  bool
}

// Open 创建日志目录与本次运行的日志文件，并写入文件头。
func Open(opts Options) (*Logger, error) {
	if opts.Dir == "" {
		return nil, errors.New("日志目录不能为空")
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	if err := os.MkdirAll(opts.Dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建日志目录 %s: %w", opts.Dir, err)
	}

	start := now()
	file, name, err := createLogFile(opts.Dir, start)
	if err != nil {
		return nil, err
	}

	header := fmt.Sprintf("# 启动时间 %s\n# 日志文件 %s\n\n",
		start.Format(headLayout), filepath.Base(name))
	if _, err := io.WriteString(file, header); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("写入日志文件头 %s: %w", name, err)
	}

	return &Logger{
		file:    file,
		now:     now,
		min:     parseLevel(opts.Level),
		sink:    opts.Sink,
		console: opts.Console,
		color:   opts.ConsoleColor,
	}, nil
}

// createLogFile 以 YYYY.M.D_HHMM.log 命名创建文件。
// 小时与分钟都两位补零（与参考实现 now.strftime("%H%M") 一致，例如 03:05 -> _0305），
// 月、日不补零。同一分钟已存在时依次尝试 _2、_3…（放在 .log 之前）。
// 使用 O_EXCL 保证并发启动时不会互相覆盖。
func createLogFile(dir string, start time.Time) (*os.File, string, error) {
	base := fmt.Sprintf("%d.%d.%d_%02d%02d",
		start.Year(), int(start.Month()), start.Day(), start.Hour(), start.Minute())
	for i := 1; i <= maxSameMinuteFiles; i++ {
		name := base + ".log"
		if i > 1 {
			name = fmt.Sprintf("%s_%d.log", base, i)
		}
		path := filepath.Join(dir, name)
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			return file, path, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, "", fmt.Errorf("创建日志文件 %s: %w", path, err)
		}
	}
	return nil, "", fmt.Errorf("同一分钟的日志文件超过 %d 个: %s", maxSameMinuteFiles, base)
}

// parseLevel 把配置值转成阈值；空值或未知值按 info 处理。
func parseLevel(name string) int {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "trace":
		return levelTrace
	case "debug":
		return levelDebug
	case "warn":
		return levelWarn
	case "error":
		return levelError
	default:
		return levelInfo
	}
}

// Close 写入关闭时间并关闭文件。重复调用返回 nil。
func (l *Logger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	// 先置位，保证并发写日志在关闭过程中被丢弃，不会写到已关闭的文件。
	l.closed = true

	tail := fmt.Sprintf("\n# 关闭时间 %s\n", l.now().Format(headLayout))
	_, writeErr := io.WriteString(l.file, tail)
	closeErr := l.file.Close()

	if writeErr != nil {
		return fmt.Errorf("写入日志文件尾: %w", writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("关闭日志文件: %w", closeErr)
	}
	return nil
}

// Trace 记录 TRACE 级别日志。
func (l *Logger) Trace(format string, args ...any) { l.log(levelTrace, format, args...) }

// Debug 记录 DEBUG 级别日志。
func (l *Logger) Debug(format string, args ...any) { l.log(levelDebug, format, args...) }

// Info 记录 INFO 级别日志。
func (l *Logger) Info(format string, args ...any) { l.log(levelInfo, format, args...) }

// Warn 记录 WARN 级别日志。
func (l *Logger) Warn(format string, args ...any) { l.log(levelWarn, format, args...) }

// Error 记录 ERROR 级别日志。
func (l *Logger) Error(format string, args ...any) { l.log(levelError, format, args...) }

// log 在过滤后写一行日志：先文件、后 Sink，两者用同一时间戳。
// 写文件失败无处上报（方法无返回值），保持与参考实现一致：静默忽略。
func (l *Logger) log(level int, format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed || level < l.min {
		return
	}

	msg := format
	if len(args) > 0 {
		msg = fmt.Sprintf(format, args...)
	}
	timeStr := l.now().Format(timeLayout)
	body := fmt.Sprintf("[%s] [%s] %s", timeStr, levelLabels[level], msg)
	// 文件始终写无颜色正文，保持原有格式。
	_, _ = io.WriteString(l.file, body+"\n")
	if l.console != nil {
		consoleLine := body
		if l.color {
			consoleLine = levelColors[level] + body + ansiReset
		}
		// 控制台写失败（例如窗口已关闭）不影响文件日志。
		_, _ = io.WriteString(l.console, consoleLine+"\n")
	}

	if l.sink != nil {
		l.sink.AddLog(timeStr, levelNames[level], msg)
	}
}
