package verifytest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
)

func TestRunValidVersion(t *testing.T) {
	env := verifyBuildEnv(t, verifyTestOptions{})

	report, err := Run(context.Background(), Options{
		Task:      env.task,
		IndexPath: env.indexPath,
	})
	if err != nil {
		t.Fatalf("Run 返回错误: %v", err)
	}
	if len(report.Errors) != 0 {
		t.Fatalf("合法版本不应有错误: %v", report.Errors)
	}
	if len(report.Warnings) != 0 {
		t.Fatalf("合法版本不应有警告: %v", report.Warnings)
	}
	if report.FilesChecked != 6 {
		t.Fatalf("FilesChecked = %d，期望 6", report.FilesChecked)
	}
	if report.VolumesChecked != 3 {
		t.Fatalf("VolumesChecked = %d，期望 3", report.VolumesChecked)
	}
	if report.BlocksChecked != env.totalBlocks {
		t.Fatalf("BlocksChecked = %d，期望 %d", report.BlocksChecked, env.totalBlocks)
	}

	// VersionID 指定版本与最新版本应得到相同结果。
	report, err = Run(context.Background(), Options{
		Task:      env.task,
		IndexPath: env.indexPath,
		VersionID: env.filesetID,
	})
	if err != nil {
		t.Fatalf("指定 VersionID 后 Run 返回错误: %v", err)
	}
	if len(report.Errors) != 0 || len(report.Warnings) != 0 {
		t.Fatalf("指定合法版本不应有问题: errors=%v warnings=%v",
			report.Errors, report.Warnings)
	}
}

// TestRunReusesBlockListContentAndBlockQueries 一次校验 run 内 blocklist 块内容
// 只读取一次，每个数据卷的块列表只查询一次，结果与优化前一致。
func TestRunReusesBlockListContentAndBlockQueries(t *testing.T) {
	env := verifyBuildEnv(t, verifyTestOptions{})

	var cacheHits, diskReads int
	oldContentHook := blockListContentHook
	blockListContentHook = func(source, hash string) {
		if hash != env.blockListHash {
			return
		}
		switch source {
		case "cache":
			cacheHits++
		case "disk":
			diskReads++
		}
	}
	t.Cleanup(func() { blockListContentHook = oldContentHook })

	var queryCounts []int64
	oldQueryHook := volumeBlocksQueryHook
	volumeBlocksQueryHook = func(volumeID int64) { queryCounts = append(queryCounts, volumeID) }
	t.Cleanup(func() { volumeBlocksQueryHook = oldQueryHook })

	report, err := Run(context.Background(), Options{Task: env.task, IndexPath: env.indexPath})
	if err != nil {
		t.Fatalf("Run 返回错误: %v", err)
	}
	if len(report.Errors) != 0 || len(report.Warnings) != 0 {
		t.Fatalf("合法版本不应有问题: errors=%v warnings=%v", report.Errors, report.Warnings)
	}
	if report.BlocksChecked != env.totalBlocks {
		t.Fatalf("BlocksChecked = %d，期望 %d", report.BlocksChecked, env.totalBlocks)
	}
	if cacheHits != 1 {
		t.Fatalf("blocklist 块命中内容缓存 %d 次，期望 1", cacheHits)
	}
	if diskReads != 0 {
		t.Fatalf("blocklist 块回退读取 %d 次，期望 0", diskReads)
	}
	if len(queryCounts) != 1 {
		t.Fatalf("按卷查询块列表 %d 次（%v），期望每个数据卷 1 次", len(queryCounts), queryCounts)
	}
}

// TestRunTamperedBlockListContent 缓存只在块内容哈希校验通过时生效；blocklist
// 块被篡改时仍回退到读取器，并报告与优化前相同的错误。
func TestRunTamperedBlockListContent(t *testing.T) {
	env := verifyBuildEnv(t, verifyTestOptions{})
	entries := verifyReadZipEntries(t, env.dblock.Path)
	data, ok := entries[env.blockListHash]
	if !ok {
		t.Fatalf("数据卷中不存在 blocklist 块 %s", env.blockListHash)
	}
	tampered := append([]byte(nil), data...)
	tampered[0] ^= 0xFF
	verifyTamperDBlockEntry(t, env.dblock.Path, env.blockListHash, tampered)

	var diskReads int
	oldHook := blockListContentHook
	blockListContentHook = func(source, hash string) {
		if hash == env.blockListHash && source == "disk" {
			diskReads++
		}
	}
	t.Cleanup(func() { blockListContentHook = oldHook })

	report, err := Run(context.Background(), Options{Task: env.task, IndexPath: env.indexPath})
	if err != nil {
		t.Fatalf("Run 返回错误: %v", err)
	}
	if !verifyContains(report.Errors, "内容哈希") {
		t.Fatalf("篡改 blocklist 块应产生内容哈希错误: %v", report.Errors)
	}
	if !verifyContains(report.Errors, "读取 blocklist 块") {
		t.Fatalf("篡改 blocklist 块应产生读取失败错误: %v", report.Errors)
	}
	if diskReads != 1 {
		t.Fatalf("blocklist 块回退读取 %d 次，期望 1", diskReads)
	}
}

func TestRunUsesIndexDir(t *testing.T) {
	env := verifyBuildEnv(t, verifyTestOptions{})

	report, err := Run(context.Background(), Options{
		Task:     env.task,
		IndexDir: filepath.Dir(env.indexPath),
	})
	if err != nil {
		t.Fatalf("Run 返回错误: %v", err)
	}
	if len(report.Errors) != 0 || len(report.Warnings) != 0 {
		t.Fatalf("IndexDir 解析不应产生问题: errors=%v warnings=%v",
			report.Errors, report.Warnings)
	}
}

func TestRunMissingDBlock(t *testing.T) {
	env := verifyBuildEnv(t, verifyTestOptions{})
	if err := os.Remove(env.dblock.Path); err != nil {
		t.Fatalf("删除数据卷失败: %v", err)
	}

	report, err := Run(context.Background(), Options{Task: env.task, IndexPath: env.indexPath})
	if err != nil {
		t.Fatalf("Run 返回错误: %v", err)
	}
	if len(report.Errors) == 0 {
		t.Fatal("数据卷缺失应产生错误")
	}
	if !verifyContains(report.Errors, "缺失") {
		t.Fatalf("错误中没有缺失提示: %v", report.Errors)
	}
}

func TestRunTamperedBlockContent(t *testing.T) {
	env := verifyBuildEnv(t, verifyTestOptions{})
	name := env.dataBlocks[0].Hash
	entries := verifyReadZipEntries(t, env.dblock.Path)
	data := entries[name]
	data[0] ^= 0xFF
	verifyTamperDBlockEntry(t, env.dblock.Path, name, data)

	report, err := Run(context.Background(), Options{Task: env.task, IndexPath: env.indexPath})
	if err != nil {
		t.Fatalf("Run 返回错误: %v", err)
	}
	if !verifyContains(report.Errors, "内容哈希") {
		t.Fatalf("篡改块内容应产生内容哈希错误: %v", report.Errors)
	}
}

// TestRunDBlockBlockReadIsLimited 索引记录的块大小远小于实际条目时，校验
// 应按索引大小限制读取并报告超限，而不是无限制读完整条目。
func TestRunDBlockBlockReadIsLimited(t *testing.T) {
	env := verifyBuildEnv(t, verifyTestOptions{})
	name := env.dataBlocks[0].Hash
	entries := verifyReadZipEntries(t, env.dblock.Path)
	entries[name] = []byte(strings.Repeat("A", int(verifyTestBlocksize)+1024))
	verifyWriteZip(t, env.dblock.Path, entries)

	report, err := Run(context.Background(), Options{Task: env.task, IndexPath: env.indexPath})
	if err != nil {
		t.Fatalf("Run 返回错误: %v", err)
	}
	if !verifyContains(report.Errors, "超过索引记录") {
		t.Fatalf("应报告块内容超限: %v", report.Errors)
	}
}

func TestRunBlockHashMismatch(t *testing.T) {
	env := verifyBuildEnv(t, verifyTestOptions{})
	oldName := env.dataBlocks[0].Hash
	newName := core.HashBase64([]byte("renamed block"))
	verifyRenameDBlockEntry(t, env.dblock.Path, oldName, newName)

	report, err := Run(context.Background(), Options{Task: env.task, IndexPath: env.indexPath})
	if err != nil {
		t.Fatalf("Run 返回错误: %v", err)
	}
	if !verifyContains(report.Errors, "未记录的块条目") &&
		!verifyContains(report.Errors, "缺少") {
		t.Fatalf("替换块表哈希应产生条目/缺失错误: %v", report.Errors)
	}
}

func TestRunTamperedDListCounts(t *testing.T) {
	env := verifyBuildEnv(t, verifyTestOptions{})
	verifyTamperDList(t, env.dlist.Path, func(info *volume.FileSetInfo) {
		info.FileCount++
		info.TotalSize += 10
	})

	report, err := Run(context.Background(), Options{Task: env.task, IndexPath: env.indexPath})
	if err != nil {
		t.Fatalf("Run 返回错误: %v", err)
	}
	if !verifyContains(report.Errors, "file_count") {
		t.Fatalf("篡改 file_count 应产生错误: %v", report.Errors)
	}
	if !verifyContains(report.Errors, "total_size") {
		t.Fatalf("篡改 total_size 应产生错误: %v", report.Errors)
	}
}

func TestRunOrphanBlock(t *testing.T) {
	env := verifyBuildEnv(t, verifyTestOptions{
		extraBlocks: [][]byte{[]byte("orphan block not referenced by any blockset")},
	})

	report, err := Run(context.Background(), Options{Task: env.task, IndexPath: env.indexPath})
	if err != nil {
		t.Fatalf("Run 返回错误: %v", err)
	}
	if len(report.Errors) != 0 {
		t.Fatalf("孤儿块不应产生错误: %v", report.Errors)
	}
	if !verifyContains(report.Warnings, "未引用") {
		t.Fatalf("应报告孤儿块警告: %v", report.Warnings)
	}
	if report.BlocksChecked != env.totalBlocks {
		t.Fatalf("BlocksChecked = %d，期望 %d（含孤儿块）",
			report.BlocksChecked, env.totalBlocks)
	}
}

func TestRunExtraVolumeFile(t *testing.T) {
	env := verifyBuildEnv(t, verifyTestOptions{})
	extraName := env.task.ID + "_b" + strings.Repeat("0", 32) + ".dblock.zip"
	extraPath := volume.Path(env.target, extraName)
	if got := filepath.Base(filepath.Dir(extraPath)); got != volume.DirBlocks {
		t.Fatalf("额外 dblock 应位于 %s/，实际父目录 %q", volume.DirBlocks, got)
	}
	if err := os.MkdirAll(filepath.Dir(extraPath), 0o755); err != nil {
		t.Fatalf("创建额外卷目录失败: %v", err)
	}
	data, err := os.ReadFile(env.dblock.Path)
	if err != nil {
		t.Fatalf("读取数据卷失败: %v", err)
	}
	if err := os.WriteFile(extraPath, data, 0o644); err != nil {
		t.Fatalf("写入额外卷文件失败: %v", err)
	}

	report, err := Run(context.Background(), Options{Task: env.task, IndexPath: env.indexPath})
	if err != nil {
		t.Fatalf("Run 返回错误: %v", err)
	}
	if len(report.Errors) != 0 {
		t.Fatalf("额外卷文件不应产生错误: %v", report.Errors)
	}
	if !verifyContains(report.Warnings, "未记录") {
		t.Fatalf("应报告未记录的卷文件: %v", report.Warnings)
	}
	if _, err := os.Stat(extraPath); err != nil {
		t.Fatalf("校验不应删除额外卷文件: %v", err)
	}
}

func TestRunExtraVolumeFilesSummary(t *testing.T) {
	env := verifyBuildEnv(t, verifyTestOptions{})
	extras := []string{
		env.task.ID + "_b" + strings.Repeat("0", 32) + ".dblock.zip",
		env.task.ID + "_i" + strings.Repeat("1", 32) + ".dindex.zip",
		env.task.ID + "_20261208_040000.dlist.zip",
	}
	sizes := []int{100, 2048, 500}
	for i, name := range extras {
		path := volume.Path(env.target, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("创建额外卷目录失败: %v", err)
		}
		if err := os.WriteFile(path, []byte(strings.Repeat("x", sizes[i])), 0o644); err != nil {
			t.Fatalf("写入额外卷文件失败: %v", err)
		}
	}

	report, err := Run(context.Background(), Options{Task: env.task, IndexPath: env.indexPath})
	if err != nil {
		t.Fatalf("Run 返回错误: %v", err)
	}
	if len(report.Errors) != 0 {
		t.Fatalf("额外卷文件不应产生错误: %v", report.Errors)
	}
	var matched []string
	for _, warning := range report.Warnings {
		if strings.Contains(warning, "未记录的卷") {
			matched = append(matched, warning)
		}
	}
	if len(matched) != 1 {
		t.Fatalf("Warnings = %v，期望只产生一条多余卷汇总", report.Warnings)
	}
	for _, want := range []string{
		"3 个索引库未记录的卷",
		"dlist 1 / dblock 1 / dindex 1",
		"共 2.6 KB",
	} {
		if !strings.Contains(matched[0], want) {
			t.Errorf("汇总 warning 缺少 %q: %s", want, matched[0])
		}
	}
}

func TestRunNoVersions(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("创建目标目录失败: %v", err)
	}
	indexPath := filepath.Join(root, "index", verifyTestTaskID+".db")
	db, err := index.Open(indexPath)
	if err != nil {
		t.Fatalf("创建索引库失败: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("关闭索引库失败: %v", err)
	}

	report, err := Run(context.Background(), Options{
		Task:      config.Task{ID: verifyTestTaskID, TargetPath: target},
		IndexPath: indexPath,
	})
	if err != nil {
		t.Fatalf("没有版本时 Run 不应返回错误: %v", err)
	}
	if report.VolumesChecked != 0 || report.BlocksChecked != 0 || report.FilesChecked != 0 {
		t.Fatalf("没有版本时计数应为 0: %+v", report)
	}
	if len(report.Errors) != 0 || len(report.Warnings) != 0 {
		t.Fatalf("没有版本时不应有问题: %+v", report)
	}
}

func TestRunCanceledContext(t *testing.T) {
	env := verifyBuildEnv(t, verifyTestOptions{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	report, err := Run(ctx, Options{Task: env.task, IndexPath: env.indexPath})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("取消后应返回 context.Canceled，实际: %v", err)
	}
	if len(report.Errors) != 0 || len(report.Warnings) != 0 {
		t.Fatalf("取消后不应继续收集问题: %+v", report)
	}
}
