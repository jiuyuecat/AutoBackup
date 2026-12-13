package web

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"autobackup/internal/autoupdate"
	"autobackup/internal/config"
	"autobackup/internal/fsutil"
	"autobackup/internal/update"
	"autobackup/internal/version"
)

// 自动更新下载源：仓库 bin/ 目录同时镜像到 Gitee 与 GitHub，国内走 Gitee。
// 值末尾不带斜杠，拼文件名时统一由 joinUpdateURL 处理。
var updateSourceURLs = map[string]string{
	"gitee":  "https://gitee.com/jiuyuecat/AutoBackup/raw/main/bin",
	"github": "https://raw.githubusercontent.com/jiuyuecat/AutoBackup/main/bin",
}

// 以下包级变量仅为测试注入替身：生产环境使用真实 HTTP 客户端、可执行文件
// 路径、进程启动函数与下载实现。
var (
	updateHTTPClient = &http.Client{Timeout: 15 * time.Second}
	updateExecutable = os.Executable
	downloadUpdateGZ = autoupdate.DownloadGZ
)

// startUpdateProcess 启动更新器进程并立即释放句柄。抽成变量返回 error，
// 便于测试注入替身而不真正启动进程。
var startUpdateProcess = func(path string, args []string, attr *os.ProcAttr) error {
	proc, err := os.StartProcess(path, args, attr)
	if err != nil {
		return err
	}
	return proc.Release()
}

// updateFileNameMaxBytes 是 checksums.txt 的大小上限；正常文件只有几行。
const updateFileNameMaxBytes = 1 << 20

// updateApplyMu 串行化 apply：并发请求会写同一个 {exe目录}/tmp/autobackup-new
// 并各自启动更新器，必须避免互相覆盖。下载耗时较长，第二个请求直接返回 409
// 而不是排队等待。
var updateApplyMu sync.Mutex

// updateGateBusy 判断当前是否有备份/恢复/校验任务在运行，有则禁止原地更新。
// 抽成变量便于测试直接构造拒绝对话；生产实现只读各管理器的 Busy 快照。
var updateGateBusy = func(s *Server) bool {
	if s.sched != nil && s.sched.Busy() {
		return true
	}
	if s.restore != nil && s.restore.Busy() {
		return true
	}
	if s.repair != nil && s.repair.Busy() {
		return true
	}
	return false
}

// updateRequest 是两个更新接口共用的请求体。
type updateRequest struct {
	Source string `json:"source"`
}

// updateApplyResponse 是 POST /api/update/apply 的成功响应。
type updateApplyResponse struct {
	OK            bool   `json:"ok"`
	Stage         string `json:"stage"`
	LatestVersion string `json:"latest_version"`
	Message       string `json:"message"`
}

// updateDownloadResponse 是 POST /api/update/download 的成功响应。
type updateDownloadResponse struct {
	OK      bool   `json:"ok"`
	Path    string `json:"path"`
	Version string `json:"version"`
}

// handleUpdateApply 处理 POST /api/update/apply：下载并校验新版本，解压到
// {exe目录}/tmp/，再启动一个“更新器”模式的新进程等待当前进程退出后替换。
//
// 本接口不主动关闭主进程：用户可能仍有页面操作或未完成任务，更新器只在
// 检测到本进程退出后才执行替换，符合“请关闭当前程序以完成替换”的提示。
func (s *Server) handleUpdateApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, r, "POST")
		return
	}
	var req updateRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	base, ok := updateSourceURLs[strings.ToLower(strings.TrimSpace(req.Source))]
	if !ok {
		writeError(w, r, http.StatusBadRequest, "source 必须是 gitee 或 github")
		return
	}
	if updateGateBusy(s) {
		writeError(w, r, http.StatusConflict, "有任务正在运行，请稍后再更新")
		return
	}
	// 同一时刻只允许一个 apply：两个请求会写同一个临时程序并各起一个更新器。
	if !updateApplyMu.TryLock() {
		writeError(w, r, http.StatusConflict, "更新正在进行中，请稍后再试")
		return
	}
	defer updateApplyMu.Unlock()

	exePath, err := updateExecutable()
	if err != nil {
		writeInternalError(w, r, "定位程序路径失败", err, "无法定位当前程序路径")
		return
	}
	exeDir := filepath.Dir(exePath)
	tmpDir := filepath.Join(exeDir, "tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		logWebError("创建更新临时目录失败", err)
		writeError(w, r, http.StatusForbidden, "当前程序目录无写入权限，无法自动替换，请使用下载新版本功能")
		return
	}
	if err := probeWritable(tmpDir); err != nil {
		logWebError("检查程序目录写入权限失败", err)
		writeError(w, r, http.StatusForbidden, "当前程序目录无写入权限，无法自动替换，请使用下载新版本功能")
		return
	}

	latest, err := s.latestUpdate(r.Context())
	if err != nil {
		writeInternalError(w, r, "检查更新失败", err, "检查更新失败，请稍后重试")
		return
	}
	if latest == "" {
		writeError(w, r, http.StatusBadRequest, "没有可用的新版本")
		return
	}

	gzName := fsutil.AssetGZName(latest)
	expected, err := fetchUpdateChecksum(r.Context(), base, gzName)
	if err != nil {
		writeInternalError(w, r, "获取更新校验和失败", err, "下载校验文件失败，请稍后重试")
		return
	}

	newExe := filepath.Join(tmpDir, "autobackup-new"+assetExt(gzName))
	if err := os.MkdirAll(filepath.Dir(newExe), 0o755); err != nil {
		writeInternalError(w, r, "创建更新临时目录失败", err, "创建更新临时目录失败")
		return
	}
	if _, err := downloadUpdateGZ(r.Context(), updateHTTPClient, joinUpdateURL(base, gzName), expected, newExe); err != nil {
		writeInternalError(w, r, "下载新版本失败", err, "下载新版本失败，请使用下载新版本功能")
		return
	}
	// gzip 解压出的文件默认 0644；Linux 上必须可执行才能作为更新器启动。
	// Windows 上 Chmod 只影响只读位，无副作用。
	if err := os.Chmod(newExe, 0o755); err != nil {
		_ = os.Remove(newExe)
		writeInternalError(w, r, "设置新程序权限失败", err, "下载新版本失败，请使用下载新版本功能")
		return
	}

	arg := fmt.Sprintf("--apply-update=%d|%s|%s", os.Getpid(), newExe, exePath)
	attr := &os.ProcAttr{Dir: exeDir, Env: os.Environ(), Files: updateStdio()}
	if err := startUpdateProcess(newExe, []string{newExe, arg}, attr); err != nil {
		_ = os.Remove(newExe)
		writeInternalError(w, r, "启动更新器失败", err, "启动更新器失败，请使用下载新版本功能")
		return
	}

	writeJSON(w, r, http.StatusOK, updateApplyResponse{
		OK:            true,
		Stage:         "restarting",
		LatestVersion: latest,
		Message:       "更新已准备，请关闭当前程序以完成替换",
	})
}

// handleUpdateDownload 处理 POST /api/update/download：下载并校验新版本，
// 解压成带版本号的程序文件放在 exe 同级目录，由用户手动替换。
// 该接口不替换、不重启，因此不做任务门禁与目录权限探测。
func (s *Server) handleUpdateDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, r, "POST")
		return
	}
	var req updateRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	base, ok := updateSourceURLs[strings.ToLower(strings.TrimSpace(req.Source))]
	if !ok {
		writeError(w, r, http.StatusBadRequest, "source 必须是 gitee 或 github")
		return
	}

	latest, err := s.latestUpdate(r.Context())
	if err != nil {
		writeInternalError(w, r, "检查更新失败", err, "检查更新失败，请稍后重试")
		return
	}
	if latest == "" {
		writeError(w, r, http.StatusBadRequest, "没有可用的新版本")
		return
	}

	exePath, err := updateExecutable()
	if err != nil {
		writeInternalError(w, r, "定位程序路径失败", err, "无法定位当前程序路径")
		return
	}
	exeDir := filepath.Dir(exePath)
	if err := os.MkdirAll(exeDir, 0o755); err != nil {
		writeInternalError(w, r, "创建程序目录失败", err, "创建程序目录失败")
		return
	}

	gzName := fsutil.AssetGZName(latest)
	expected, err := fetchUpdateChecksum(r.Context(), base, gzName)
	if err != nil {
		writeInternalError(w, r, "获取更新校验和失败", err, "下载校验文件失败，请稍后重试")
		return
	}

	name := "autobackup-v" + trimVersionPrefix(latest) + "_" + assetPlatform(gzName) + assetExt(gzName)
	dest := filepath.Join(exeDir, name)
	if _, err := downloadUpdateGZ(r.Context(), updateHTTPClient, joinUpdateURL(base, gzName), expected, dest); err != nil {
		writeInternalError(w, r, "下载新版本失败", err, "下载新版本失败，请稍后重试")
		return
	}
	if err := os.Chmod(dest, 0o755); err != nil {
		_ = os.Remove(dest)
		writeInternalError(w, r, "设置新程序权限失败", err, "下载新版本失败，请稍后重试")
		return
	}

	writeJSON(w, r, http.StatusOK, updateDownloadResponse{OK: true, Path: dest, Version: latest})
}

// latestUpdate 读取（可选的）预发布开关并检查更新，返回可用的最新版本号。
// 没有可用更新时返回空字符串，不当成错误，由调用方映射为 400。
func (s *Server) latestUpdate(ctx context.Context) (string, error) {
	includePrerelease := false
	if s.store != nil {
		settings, err := s.store.GetSettings(ctx)
		if err != nil {
			logWebError("读取更新设置失败", err)
		} else {
			includePrerelease = settings[config.SettingUpdatePrerelease] == "true"
		}
	}
	result, err := checkUpdate(ctx, version.Version, includePrerelease)
	if err != nil {
		return "", err
	}
	if result.Status != update.StatusUpdateAvailable {
		return "", nil
	}
	return strings.TrimSpace(result.LatestVersion), nil
}

// probeWritable 在 dir 下创建并删除一个探测文件，用于确认当前用户能否在
// 程序目录写入。测试文件固定名，写完立即清理；失败即认为无写权限。
func probeWritable(dir string) error {
	path := filepath.Join(dir, "update-probe")
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	closeErr := f.Close()
	removeErr := os.Remove(path)
	if closeErr != nil {
		return closeErr
	}
	return removeErr
}

// fetchUpdateChecksum 下载 base/checksums.txt 并取出 gzName 对应的 SHA256。
// 文件缺失、状态非 200 或缺少该文件条目都返回错误。
func fetchUpdateChecksum(ctx context.Context, base, gzName string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, joinUpdateURL(base, "checksums.txt"), nil)
	if err != nil {
		return "", fmt.Errorf("构造校验文件请求失败: %w", err)
	}
	req.Header.Set("User-Agent", "autobackup")

	resp, err := updateHTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("下载校验文件失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("下载校验文件失败，HTTP %d", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, updateFileNameMaxBytes))
	if err != nil {
		return "", fmt.Errorf("读取校验文件失败: %w", err)
	}
	sum, ok := autoupdate.ParseChecksums(data)[gzName]
	if !ok || sum == "" {
		return "", fmt.Errorf("校验文件中缺少 %s 的 SHA256", gzName)
	}
	return sum, nil
}

// updateStdio 返回可继承的标准句柄，供更新器子进程输出诊断。Windows 服务
// 场景下标准句柄可能无效，此时用 nil 占位（子进程该项关闭），避免
// StartProcess 复制无效句柄失败。
func updateStdio() []*os.File {
	out := make([]*os.File, 3)
	for i, f := range []*os.File{os.Stdin, os.Stdout, os.Stderr} {
		if f == nil {
			continue
		}
		if _, err := f.Stat(); err == nil {
			out[i] = f
		}
	}
	return out
}

// joinUpdateURL 把源地址与文件名拼成 URL，避免出现双斜杠。
func joinUpdateURL(base, name string) string {
	return strings.TrimRight(base, "/") + "/" + name
}

// assetExt 从 gz 文件名推导可执行文件扩展名：win_x64 的产物带 .exe，
// linux 产物不带。gz 名固定为 `autobackup_{平台}[.exe].gz`。
func assetExt(gzName string) string {
	return filepath.Ext(strings.TrimSuffix(gzName, ".gz"))
}

// assetPlatform 从 gz 文件名提取平台标识（如 win_x64 / linux_x64），用于
// 手动下载时的带版本文件名。格式不符合预期时退回去掉扩展名后的整名。
func assetPlatform(gzName string) string {
	base := strings.TrimSuffix(strings.TrimSuffix(gzName, ".gz"), ".exe")
	if tag := strings.TrimPrefix(base, "autobackup_"); tag != base && tag != "" {
		return tag
	}
	return base
}

// trimVersionPrefix 去掉版本号的可选 v/V 前缀，避免生成 vv1.2.8 这类名字。
func trimVersionPrefix(version string) string {
	version = strings.TrimSpace(version)
	return strings.TrimPrefix(strings.TrimPrefix(version, "v"), "V")
}
