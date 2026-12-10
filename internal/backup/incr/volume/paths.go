package volume

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// 卷在目标目录中的布局：
//
//	{target}/
//	  {task}_YYYYMMDD_HHMMSS.dlist.zip   版本清单
//	  dblock/{task}_b...dblock.zip       数据卷
//	  dindex/{task}_i...dindex.zip       索引卷
//	  .tmp/                              写入临时文件
//
// 全量任务的 zip 保持放在 {target} 根目录。路径统一由本文件计算，业务包
// 不得再用 filepath.Join(target, name) 拼卷路径。
const (
	// DirBlocks 是数据卷子目录名。
	DirBlocks = "dblock"
	// DirIndexes 是索引卷子目录名。
	DirIndexes = "dindex"
)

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

// RelativePath 返回卷相对目标目录的路径（用于日志、pending 清单展示）。
func RelativePath(name string) string {
	if sub := SubdirForVolume(name); sub != "" {
		return sub + "/" + name
	}
	return name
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

// DiskFile 是目标目录布局中的一个正式卷文件。
type DiskFile struct {
	Name    string    // 文件名
	Rel     string    // 相对目标目录，如 dblock/xxx.dblock.zip
	Size    int64     // 字节数
	ModTime time.Time // 修改时间
}

// ScanLayout 扫描目标目录中的三类正式卷：
//   - 根目录下的 .dlist.zip；
//   - dblock/ 下的 .dblock.zip；
//   - dindex/ 下的 .dindex.zip。
//
// 子目录不存在时跳过；非普通文件忽略。结果按 Rel 升序。
func ScanLayout(targetDir string) ([]DiskFile, error) {
	out := make([]DiskFile, 0)
	appendDir := func(dir, wantSuffix string) error {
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
			name := entry.Name()
			if !strings.HasSuffix(name, wantSuffix) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				continue
			}
			rel := name
			if dir != targetDir {
				rel = filepath.Base(dir) + "/" + name
			}
			out = append(out, DiskFile{Name: name, Rel: filepath.ToSlash(rel), Size: info.Size(), ModTime: info.ModTime()})
		}
		return nil
	}
	if err := appendDir(targetDir, dlistSuffix); err != nil {
		return nil, err
	}
	if err := appendDir(filepath.Join(targetDir, DirBlocks), dblockSuffix); err != nil {
		return nil, err
	}
	if err := appendDir(filepath.Join(targetDir, DirIndexes), dindexSuffix); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Rel < out[j].Rel })
	return out, nil
}
