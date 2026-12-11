package volume

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// 卷在目标目录中的布局：
//
//	{target}/
//	  {task}_YYYYMMDD_HHMMSS.dlist.zip   版本清单
//	  dblock/{task}_b...dblock.zip       数据卷
//	  dindex/{task}_i...dindex.zip       索引卷
//	  tmp/                               写入临时文件
//
// 全量任务的 zip 保持放在 {target} 根目录。路径统一由本文件计算，业务包
// 不得再用 filepath.Join(target, name) 拼卷路径。
const (
	// DirBlocks 是数据卷子目录名。
	DirBlocks = "dblock"
	// DirIndexes 是索引卷子目录名。
	DirIndexes = "dindex"
	// DirTemp 是增量卷写入时的临时目录名。临时目录不以 "." 开头，避免
	// 在 Windows 资源管理器/部分同步工具中被当作隐藏目录忽略。
	DirTemp = "tmp"
	// LegacyDirTemp 是旧版本使用的临时目录名；启动时迁移到 DirTemp。
	LegacyDirTemp = ".tmp"
)

// TempDir 返回目标的临时目录绝对路径。
func TempDir(targetDir string) string {
	return filepath.Join(targetDir, DirTemp)
}

// RemoveEmptyTempDir 删除空的临时目录。目录不存在、非空、不是目录或删除
// 失败时静默忽略；绝不递归删除。
func RemoveEmptyTempDir(targetDir string) {
	path := TempDir(targetDir)
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		return
	}
	_ = os.Remove(path)
}

// MigrateLegacyTempDir 把旧版 .tmp 目录迁移到 tmp。
//
//   - 只有旧目录存在且新目录不存在时，优先整体改名，保留 pending 清单等
//     需要参与下次清理的文件；
//   - 两个目录都存在时，只在旧目录为空时删除旧目录，绝不覆盖新目录；
//   - 任何错误（权限、跨设备改名失败等）都静默忽略，调用方继续使用 tmp。
func MigrateLegacyTempDir(targetDir string) {
	legacy := filepath.Join(targetDir, LegacyDirTemp)
	info, err := os.Lstat(legacy)
	if err != nil || !info.IsDir() {
		return
	}

	current := TempDir(targetDir)
	if _, err := os.Lstat(current); err != nil {
		if os.IsNotExist(err) {
			_ = os.Rename(legacy, current)
		}
		return
	}

	entries, err := os.ReadDir(legacy)
	if err != nil {
		return
	}
	if len(entries) == 0 {
		_ = os.Remove(legacy)
	}
}

// SubdirForVolume 返回卷名对应的子目录（相对目标目录）；dlist 与无法识别
// 的名字返回空串（根目录）。
func SubdirForVolume(name string) string {
	switch {
	case strings.HasSuffix(name, dblockSuffix):
		return DirBlocks
	case strings.HasSuffix(name, dindexSuffix):
		return DirIndexes
	default:
		return ""
	}
}

// Path 返回卷的正式绝对路径。
func Path(targetDir, name string) string {
	sub := SubdirForVolume(name)
	if sub == "" {
		return filepath.Join(targetDir, name)
	}
	return filepath.Join(targetDir, sub, name)
}

// EnsureLayout 创建 dblock/ 与 dindex/ 子目录；已存在时幂等。
func EnsureLayout(targetDir string) error {
	for _, dir := range []string{DirBlocks, DirIndexes} {
		if err := os.MkdirAll(filepath.Join(targetDir, dir), 0o755); err != nil {
			return err
		}
	}
	return nil
}

// DiskFile 是目标目录布局中的一个文件。
type DiskFile struct {
	Name string // 文件名
	Rel  string // 相对目标目录，如 dblock/xxx.dblock.zip
	Size int64  // 字节数
}

// ScanFiles 扫描目标根目录、dblock/ 与 dindex/ 三个位置的全部普通文件。
//
// 目录、符号链接与 tmp/、corrupt-*/ 隔离目录不在结果中；Rel 统一使用 "/" 分隔，
// 根目录文件就是文件名。子目录不存在时跳过。结果按 Rel 升序。
func ScanFiles(targetDir string) ([]DiskFile, error) {
	out := make([]DiskFile, 0)
	appendDir := func(dir, prefix string) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		for _, entry := range entries {
			if !entry.Type().IsRegular() {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				continue
			}
			out = append(out, DiskFile{
				Name: entry.Name(),
				Rel:  prefix + entry.Name(),
				Size: info.Size(),
			})
		}
		return nil
	}
	if err := appendDir(targetDir, ""); err != nil {
		return nil, err
	}
	if err := appendDir(filepath.Join(targetDir, DirBlocks), DirBlocks+"/"); err != nil {
		return nil, err
	}
	if err := appendDir(filepath.Join(targetDir, DirIndexes), DirIndexes+"/"); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Rel < out[j].Rel })
	return out, nil
}

// ScanLayout 扫描目标目录中的三类正式卷：
//   - 根目录下的 .dlist.zip；
//   - dblock/ 下的 .dblock.zip；
//   - dindex/ 下的 .dindex.zip。
//
// 基于 ScanFiles 的结果按“位置 + 后缀”过滤，卷放错子目录时不算正式卷；
// 子目录不存在时跳过，非普通文件忽略。结果按 Rel 升序。
func ScanLayout(targetDir string) ([]DiskFile, error) {
	files, err := ScanFiles(targetDir)
	if err != nil {
		return nil, err
	}
	out := make([]DiskFile, 0, len(files))
	for _, file := range files {
		if !strings.HasSuffix(file.Name, layoutSuffix(file.Rel)) {
			continue
		}
		out = append(out, file)
	}
	return out, nil
}

// layoutSuffix 返回 Rel 所在位置对应卷应有的后缀。
func layoutSuffix(rel string) string {
	switch {
	case strings.HasPrefix(rel, DirBlocks+"/"):
		return dblockSuffix
	case strings.HasPrefix(rel, DirIndexes+"/"):
		return dindexSuffix
	default:
		return dlistSuffix
	}
}
