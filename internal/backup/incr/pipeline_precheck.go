package incr

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/scan"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
)

// taskIDPattern 与 config.ValidateTask 的规则一致。pipeline 可能被直接调用
// （测试、将来的 CLI），不能假设上层已经校验过任务 ID。
var taskIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// 索引库 config 的固定键与值，见 docs/DEVELOPMENT.md 第 6 节。
const (
	configKeyFormatVersion = "format_version"
	configKeyTaskID        = "task_id"
	configKeyBlocksize     = "blocksize"
	configKeyHashAlgorithm = "hash_algorithm"
	configKeyCompression   = "compression"
	configKeyCreatedAt     = "created_at"

	indexFormatVersion = "1"
)

func validTaskID(taskID string) bool {
	return taskIDPattern.MatchString(taskID)
}

// precheckPaths 校验源/目标路径并返回清理后的绝对路径。
//
// 目标目录不存在时创建（0755），并用 targetCreated 标记“本次预检新建”；
// 调用方在索引库已有历史版本时必须把它当成“备份盘未挂载”，清理刚创建的
// 空目录后报错。源与目标不能相同或互相包含。语义与全量引擎一致：先做
// 文本路径比较，再比较 EvalSymlinks 之后的真实路径。
func precheckPaths(task config.Task) (source, target string, targetCreated bool, err error) {
	if !filepath.IsAbs(task.SourcePath) {
		return "", "", false, fmt.Errorf("源路径必须是绝对路径: %s", task.SourcePath)
	}
	if !filepath.IsAbs(task.TargetPath) {
		return "", "", false, fmt.Errorf("目标路径必须是绝对路径: %s", task.TargetPath)
	}

	source = filepath.Clean(task.SourcePath)
	target = filepath.Clean(task.TargetPath)

	info, err := os.Stat(source)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", "", false, fmt.Errorf("源目录不存在: %s", task.SourcePath)
		}
		return "", "", false, fmt.Errorf("读取源目录失败 %s: %w", task.SourcePath, err)
	}
	if !info.IsDir() {
		return "", "", false, fmt.Errorf("源路径不是目录: %s", task.SourcePath)
	}

	// 先做文本路径重叠检查，避免在源目录内部创建目标目录后才报错。
	if err := checkPathRelation(source, target); err != nil {
		return "", "", false, err
	}

	info, err = os.Stat(target)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return "", "", false, fmt.Errorf("读取目标目录失败 %s: %w", task.TargetPath, err)
		}
		if err := os.MkdirAll(target, 0o755); err != nil {
			return "", "", false, fmt.Errorf("创建目标目录失败 %s: %w", task.TargetPath, err)
		}
		targetCreated = true
		if info, err = os.Stat(target); err != nil {
			return "", "", false, fmt.Errorf("读取目标目录失败 %s: %w", task.TargetPath, err)
		}
	}
	if !info.IsDir() {
		return "", "", false, fmt.Errorf("目标路径不是目录: %s", task.TargetPath)
	}

	if err := checkOverlap(source, target); err != nil {
		return "", "", false, err
	}
	if err := checkWritable(target); err != nil {
		return "", "", false, err
	}
	// 卷布局在预检阶段一次建好；失败说明目录不可用，直接终止，不进入扫描。
	if err := volume.EnsureLayout(target); err != nil {
		return "", "", false, fmt.Errorf("创建卷子目录失败 %s: %w", target, err)
	}
	return source, target, targetCreated, nil
}

// checkOverlap 拒绝源与目标相同或互相包含，包括符号链接解析后的真实路径。
func checkOverlap(source, target string) error {
	if err := checkPathRelation(source, target); err != nil {
		return err
	}
	sourceReal, err := filepath.EvalSymlinks(source)
	if err != nil {
		return nil
	}
	targetReal, err := filepath.EvalSymlinks(target)
	if err != nil {
		return nil
	}
	if sourceReal == source && targetReal == target {
		return nil
	}
	return checkPathRelation(sourceReal, targetReal)
}

func checkPathRelation(source, target string) error {
	rel, err := filepath.Rel(source, target)
	if err != nil {
		// 不同卷（Windows 盘符）必然不重叠。
		return nil
	}
	switch {
	case rel == ".":
		return fmt.Errorf("源目录与目标目录不能相同: %s", source)
	case isWithinRel(rel):
		return fmt.Errorf("目标目录不能位于源目录内部: 源 %s，目标 %s", source, target)
	}

	rel, err = filepath.Rel(target, source)
	if err != nil {
		return nil
	}
	switch {
	case rel == ".":
		return fmt.Errorf("源目录与目标目录不能相同: %s", source)
	case isWithinRel(rel):
		return fmt.Errorf("源目录不能位于目标目录内部: 源 %s，目标 %s", source, target)
	}
	return nil
}

func isWithinRel(rel string) bool {
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// checkWritable 通过实际创建并删除探测文件验证目标目录可写。
func checkWritable(dir string) error {
	probe, err := os.CreateTemp(dir, ".autobackup-probe-*")
	if err != nil {
		return fmt.Errorf("目标目录不可写 %s: %w", dir, err)
	}
	name := probe.Name()

	if _, err := probe.Write([]byte("probe")); err != nil {
		_ = probe.Close()
		_ = os.Remove(name)
		return fmt.Errorf("目标目录不可写 %s: %w", dir, err)
	}
	if err := probe.Close(); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("目标目录不可写 %s: %w", dir, err)
	}
	if err := os.Remove(name); err != nil {
		return fmt.Errorf("清理目标目录探测文件失败 %s: %w", name, err)
	}
	return nil
}

// initIndexConfig 初始化或校验索引库 config。
//
// 库为空时写入固定键；已有配置时 blocksize/hash_algorithm/format_version/
// task_id 必须与任务一致。不一致直接报错，不猜测、不迁移。
func (r *run) initIndexConfig(ctx context.Context) error {
	values, err := r.db.GetConfigMap(ctx)
	if err != nil {
		return fmt.Errorf("读取索引库配置失败: %w", err)
	}

	if len(values) == 0 {
		return r.writeInitialConfig(ctx)
	}

	wanted := []struct {
		key   string
		value string
		label string
	}{
		{configKeyFormatVersion, indexFormatVersion, "格式版本"},
		{configKeyTaskID, r.task.ID, "任务 ID"},
		{configKeyBlocksize, strconv.FormatInt(r.task.Blocksize, 10), "块大小"},
		{configKeyHashAlgorithm, core.HashAlgorithm, "哈希算法"},
	}
	for _, want := range wanted {
		got, ok := values[want.key]
		if !ok {
			return fmt.Errorf("索引库缺少配置项 %q，无法继续（不自动迁移）", want.key)
		}
		if got != want.value {
			return fmt.Errorf("索引库配置 %s=%q 与任务配置 %q 不一致，请使用原任务配置或新建索引库",
				want.label, got, want.value)
		}
	}
	return nil
}

// writeInitialConfig 在一个事务中写入首次运行所需的配置项。
func (r *run) writeInitialConfig(ctx context.Context) error {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("开始索引库配置事务失败: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	createdAt := r.startedAt.UTC().Format(time.RFC3339)
	for _, pair := range [][2]string{
		{configKeyFormatVersion, indexFormatVersion},
		{configKeyTaskID, r.task.ID},
		{configKeyBlocksize, strconv.FormatInt(r.task.Blocksize, 10)},
		{configKeyHashAlgorithm, core.HashAlgorithm},
		{configKeyCompression, core.Compression},
		{configKeyCreatedAt, createdAt},
	} {
		if err := tx.SetConfig(ctx, pair[0], pair[1]); err != nil {
			return fmt.Errorf("写入索引库配置失败: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交索引库配置失败: %w", err)
	}
	committed = true
	return nil
}

// cleanTmp 删除 {target}/tmp 下本任务前缀的残留临时文件。
//
// 只删文件名以 {taskid}_ 开头的普通文件；其他任务的文件与子目录保持不动。
// 返回的字符串是需要记入 Result 的警告（例如删除失败）。
func (r *run) cleanTmp() ([]string, error) {
	tmpDir := volume.TempDir(r.target)
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("读取临时卷目录失败 %s: %w", tmpDir, err)
	}

	prefix := r.task.ID + "_"
	warnings := make([]string, 0)
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		path := filepath.Join(tmpDir, entry.Name())
		if entry.IsDir() {
			warnings = append(warnings, fmt.Sprintf("跳过临时目录 %s: 只清理本任务的临时文件", path))
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			warnings = append(warnings, fmt.Sprintf("删除残留临时文件失败 %s: %v", path, err))
		}
	}
	return warnings, nil
}

// loadPrevious 读取最新版本及其文件记录，转换为变化检测输入。
//
// 没有版本时 previous 为空切片（首次运行）。previousLookups 同时保留完整
// 的 filelookup，供未变化条目重建 dlist 记录。最新版本本身保存在
// previousFileSet，供运行前的卷状态核对使用。
func (r *run) loadPrevious(ctx context.Context) error {
	fileset, err := r.db.LatestFileSet(ctx)
	if errors.Is(err, index.ErrNotFound) {
		r.previous = []scan.PreviousEntry{}
		return nil
	}
	if err != nil {
		return fmt.Errorf("读取最新版本失败: %w", err)
	}
	r.previousFileSet = fileset

	lookups, err := r.db.ListFileLookupsByFileSet(ctx, fileset.ID)
	if err != nil {
		return fmt.Errorf("读取版本 %d 的文件列表失败: %w", fileset.ID, err)
	}

	r.previous = make([]scan.PreviousEntry, 0, len(lookups))
	for _, lookup := range lookups {
		r.previous = append(r.previous, scan.PreviousEntry{
			Path:     lookup.Path,
			Type:     lookup.Type,
			Size:     lookup.Size,
			MetaHash: lookup.MetaHash,
		})
		r.previousLookups[lookup.Path] = lookup
	}
	return nil
}

// checkVolumeState 在扫描前核对上一版本依赖的数据卷是否仍在磁盘上。
//
// 目标目录被清空或卷丢失、但索引库仍有历史版本时，源目录往往没有变化；
// 直接进入变化检测会错误地“无变化跳过”。这里按上一版本引用的 dblock 卷名
// 判断：只要有一个不在磁盘上，就清空 previous 让全部文件重新切块上传
// （重新基线），并记录 warning。只按上一版本判断，重新基线后的新版本只
// 引用现存卷，后续运行不会反复触发。
//
// usableBlockVolumes 同时供块复用判断卷是否真的可用；ListVolumes 记录但
// 磁盘文件不存在的卷一律视为不可复用。
func (r *run) checkVolumeState(ctx context.Context) error {
	files, err := volume.ScanLayout(r.target)
	if err != nil {
		return fmt.Errorf("扫描目标目录卷失败: %w", err)
	}
	onDisk := make(map[string]bool, len(files))
	for _, file := range files {
		onDisk[file.Name] = true
	}

	volumes, err := r.db.ListVolumes(ctx, "blocks")
	if err != nil {
		return fmt.Errorf("读取数据卷列表失败: %w", err)
	}
	r.usableBlockVolumes = make(map[int64]bool, len(volumes))
	for _, v := range volumes {
		r.usableBlockVolumes[v.ID] = onDisk[v.Name]
	}

	if r.previousFileSet == nil {
		return nil
	}
	names, err := r.db.ListBlockVolumeNamesByFileSet(ctx, r.previousFileSet.ID)
	if err != nil {
		return err
	}
	missing := make([]string, 0, len(names))
	for _, name := range names {
		if !onDisk[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return nil
	}

	// 让全部文件按新增处理：重新读取、重新切块。块记录本身仍可复用
	// （所在卷可用时），缺失卷中的块由 writeBlock 迁移到本次新卷。
	r.previous = []scan.PreviousEntry{}
	r.previousLookups = make(map[string]index.FileLookup)

	listed := missing
	suffix := ""
	if len(listed) > 3 {
		listed = listed[:3]
		suffix = "等"
	}
	r.warn("目标目录缺少 %d 个数据卷（%s%s），旧版本不可用，本次重新上传全部文件",
		len(missing), strings.Join(listed, "、"), suffix)
	return nil
}

// removeCreatedTarget 删除预检新建的空目标目录布局（dblock/、dindex/ 与
// 目标目录本身）。目录非空或删除失败时静默忽略，绝不递归删除用户数据。
func removeCreatedTarget(target string) {
	for _, dir := range []string{volume.DirBlocks, volume.DirIndexes} {
		_ = os.Remove(filepath.Join(target, dir))
	}
	_ = os.Remove(target)
}

// removeEmptyTmpDir 尝试删除空的 tmp 目录；目录不存在、非空或路径不是
// 目录（例如被同名普通文件占用）时静默忽略。
func (r *run) removeEmptyTmpDir() {
	volume.RemoveEmptyTempDir(r.target)
}
