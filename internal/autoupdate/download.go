// Package autoupdate 实现自动更新所需的下载环节：按平台确定发布包名、
// 从指定 URL 下载 gz、校验 SHA256、流式解压到目标文件。
//
// 设计约束（用户极重视内存）：
//   - 下载与解压全程流式，任何时刻都不把整个文件读入内存；
//   - 下载先落到 destPath+".tmp"，校验通过后才解压到 destPath+".tmp2"，
//     最后原子改名到 destPath，避免半成品覆盖可用文件；
//   - 通过 Content-Length 与流式计数双重上限防止无限响应。
package autoupdate

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

const (
	userAgent = "autobackup"

	// maxDownloadBytes 是 gz 下载体的大小上限（100MB）。发布包远小于此值，
	// 上限只为防御异常/恶意响应把磁盘写满。
	maxDownloadBytes = 100 << 20
)

// ctxReader 在每次 Read 前检查取消，保证长拷贝能及时响应 ctx。
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	select {
	case <-c.ctx.Done():
		return 0, c.ctx.Err()
	default:
	}
	return c.r.Read(p)
}

// DownloadGZ 从 url 下载 gz，校验 SHA256 后流式解压到 destPath。
//
// 流程：
//  1. GET url（UA "autobackup"），要求 200；
//  2. 流式写入 destPath+".tmp"，同时计算 SHA256；Content-Length 或实际
//     读取字节超过 100MB 时拒绝；
//  3. 摘要与 expectedSHA256 比对（忽略大小写），不符则删除临时文件报错；
//  4. gzip 流式解压到 destPath+".tmp2"，完成后先移除旧目标再 rename，
//     实现原子覆盖；目标已存在时会被覆盖。
//
// 返回解压后的字节数。超时/取消由 ctx 控制。
func DownloadGZ(ctx context.Context, client *http.Client, url, expectedSHA256, destPath string) (int64, error) {
	if client == nil {
		return 0, errors.New("autoupdate: http client 为空")
	}
	expectedSHA256 = strings.ToLower(strings.TrimSpace(expectedSHA256))
	if expectedSHA256 == "" {
		return 0, errors.New("autoupdate: 缺少期望的 SHA256")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, fmt.Errorf("autoupdate: 构造请求失败: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("autoupdate: 请求失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("autoupdate: 下载失败，HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxDownloadBytes {
		return 0, fmt.Errorf("autoupdate: 响应体过大（%d 字节，上限 %d）", resp.ContentLength, int64(maxDownloadBytes))
	}

	tmpPath := destPath + ".tmp"
	tmp2Path := destPath + ".tmp2"

	// 1) 下载 gz 到临时文件并计算摘要。
	gotSHA, err := downloadToFile(ctx, resp.Body, tmpPath)
	if err != nil {
		return 0, err
	}
	if gotSHA != expectedSHA256 {
		_ = os.Remove(tmpPath)
		return 0, fmt.Errorf("autoupdate: SHA256 校验失败（期望 %s，实际 %s）", expectedSHA256, gotSHA)
	}

	// 2) 校验通过后流式解压到第二个临时文件。
	n, err := gunzipToFile(ctx, tmpPath, tmp2Path)
	_ = os.Remove(tmpPath)
	if err != nil {
		_ = os.Remove(tmp2Path)
		return 0, err
	}

	// 3) 原子替换目标：Windows 上目标存在时 rename 会失败，先移除。
	if err := os.Remove(destPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		_ = os.Remove(tmp2Path)
		return 0, fmt.Errorf("autoupdate: 移除旧目标失败: %w", err)
	}
	if err := os.Rename(tmp2Path, destPath); err != nil {
		_ = os.Remove(tmp2Path)
		return 0, fmt.Errorf("autoupdate: 重命名失败: %w", err)
	}
	return n, nil
}

// downloadToFile 把 r 流式写入 path，返回内容的 SHA256（小写 hex）。
// 读取超过 maxDownloadBytes 时报错并删除半成品。
func downloadToFile(ctx context.Context, r io.Reader, path string) (string, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return "", fmt.Errorf("autoupdate: 创建临时文件失败: %w", err)
	}

	h := sha256.New()
	// LimitReader 多读 1 字节，用于判断是否越界；配合拷贝计数双重防护。
	limited := io.LimitReader(ctxReader{ctx: ctx, r: r}, maxDownloadBytes+1)
	n, copyErr := io.Copy(io.MultiWriter(f, h), limited)
	closeErr := f.Close()

	if copyErr != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("autoupdate: 写入临时文件失败: %w", copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("autoupdate: 关闭临时文件失败: %w", closeErr)
	}
	if n > maxDownloadBytes {
		_ = os.Remove(path)
		return "", fmt.Errorf("autoupdate: 响应体超过上限 %d 字节", int64(maxDownloadBytes))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// gunzipToFile 流式解压 src 到 dst，返回解压后的字节数。
func gunzipToFile(ctx context.Context, src, dst string) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, fmt.Errorf("autoupdate: 打开临时文件失败: %w", err)
	}
	defer in.Close()

	gz, err := gzip.NewReader(in)
	if err != nil {
		return 0, fmt.Errorf("autoupdate: gzip 解析失败: %w", err)
	}
	defer gz.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, fmt.Errorf("autoupdate: 创建解压临时文件失败: %w", err)
	}

	n, copyErr := io.Copy(out, ctxReader{ctx: ctx, r: gz})
	closeErr := out.Close()
	if copyErr != nil {
		return 0, fmt.Errorf("autoupdate: 解压写入失败: %w", copyErr)
	}
	if closeErr != nil {
		return 0, fmt.Errorf("autoupdate: 关闭解压文件失败: %w", closeErr)
	}
	return n, nil
}

// DownloadToDir 下载并解压到 dir/finalName，返回完整路径。
// 目录不存在时以 0755 创建。finalName 为带版本号的固定文件名。
func DownloadToDir(ctx context.Context, client *http.Client, url, expectedSHA256, dir, finalName string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("autoupdate: 创建目录失败: %w", err)
	}
	dest := filepath.Join(dir, finalName)
	if _, err := DownloadGZ(ctx, client, url, expectedSHA256, dest); err != nil {
		return "", err
	}
	return dest, nil
}

// ParseChecksums 解析 checksums.txt，返回 map[gz文件名]小写sha256。
//
// 每行格式为 `<sha256>  <gz文件名>`，sha256sum 的二进制模式会在文件名前
// 加 `*`（如 `abc... *autobackup_win_x64.exe.gz`），此处一并兼容。空行与
// 以 # 开头的注释行忽略；字段不足或摘要长度异常的行跳过。
func ParseChecksums(data []byte) map[string]string {
	out := make(map[string]string)
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		sum := strings.ToLower(fields[0])
		if len(sum) != sha256.Size*2 {
			continue
		}
		name := strings.TrimPrefix(fields[1], "*")
		if name == "" {
			continue
		}
		out[name] = sum
	}
	return out
}
