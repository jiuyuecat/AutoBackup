package orphan

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
)

// ------------------------------- helpers ---------------------------------

func testDB(t *testing.T) *index.DB {
	t.Helper()
	db, err := index.Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("打开测试索引库失败: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("关闭测试索引库失败: %v", err)
		}
	})
	return db
}

func testTask(id, target string) config.Task {
	return config.Task{ID: id, Name: id, Type: config.TaskTypeIncremental, TargetPath: target}
}

func writeTestFile(t *testing.T, dir, name string, data string) string {
	t.Helper()
	path := volume.Path(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("创建卷子目录失败: %v", err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("写入测试文件 %s 失败: %v", path, err)
	}
	return path
}

// writeRawFile 在指定路径写入文件，用于构造放错子目录的卷。
func writeRawFile(t *testing.T, path, data string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("创建父目录失败: %v", err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("写入测试文件 %s 失败: %v", path, err)
	}
	return path
}

func insertTestVolume(t *testing.T, db *index.DB, name, volumeType string) {
	t.Helper()
	v := &index.RemoteVolume{
		Name:      name,
		Type:      volumeType,
		State:     "uploaded",
		Size:      1,
		Hash:      "hash-" + name,
		CreatedAt: "2026-12-10T00:00:00Z",
	}
	if err := db.InsertVolume(context.Background(), v); err != nil {
		t.Fatalf("插入测试卷 %q 失败: %v", name, err)
	}
}

func blockName(taskID string, fill byte) string {
	return taskID + "_b" + strings.Repeat(string(fill), 32) + ".dblock.zip"
}

func indexName(taskID string, fill byte) string {
	return taskID + "_i" + strings.Repeat(string(fill), 32) + ".dindex.zip"
}

func listName(taskID, stamp string) string {
	return taskID + "_" + stamp + ".dlist.zip"
}

func itemNames(items []Item) []string {
	names := make([]string, 0, len(items))
	for _, item := range items {
		names = append(names, item.Name)
	}
	return names
}

func itemRels(items []Item) []string {
	rels := make([]string, 0, len(items))
	for _, item := range items {
		rels = append(rels, item.Rel)
	}
	return rels
}

func mustExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Errorf("期望文件存在 %s: %v", path, err)
	}
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("期望文件不存在 %s，err = %v", path, err)
	}
}

func orphanDirs(t *testing.T, target string) []string {
	t.Helper()
	entries, err := os.ReadDir(target)
	if err != nil {
		t.Fatalf("读取目标目录失败: %v", err)
	}
	dirs := make([]string, 0)
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), quarantinePrefix) {
			dirs = append(dirs, entry.Name())
		}
	}
	return dirs
}

// ------------------------------- Analyze ---------------------------------

func TestAnalyzeSelectsUnrecordedAndSorts(t *testing.T) {
	target := t.TempDir()
	db := testDB(t)
	task := testTask("task01", target)

	list := listName(task.ID, "20261210_030000")
	blockB := blockName(task.ID, 'b')
	blockA := blockName(task.ID, 'a')
	idx := indexName(task.ID, 'c')
	recorded := blockName(task.ID, 'd')

	writeTestFile(t, target, list, "list-data")
	writeTestFile(t, target, blockB, "bbbb")
	writeTestFile(t, target, blockA, "aa")
	writeTestFile(t, target, idx, "iii")
	writeTestFile(t, target, recorded, "recorded")
	insertTestVolume(t, db, recorded, "blocks")

	// 其他任务卷、同前缀但不严格匹配的卷名、普通文件、目录形态的卷名都应被
	// 忽略 Items；前三类属于 Others（目录不是普通文件，不参与分析）。
	writeTestFile(t, target, blockName("task02", 'e'), "other")
	writeTestFile(t, target, "task01_bad.dblock.zip", "loose-name")
	writeTestFile(t, target, "task01_notes.txt", "notes")
	if err := os.Mkdir(filepath.Join(target, listName(task.ID, "20260101_000000")), 0o755); err != nil {
		t.Fatalf("创建目录形态卷名失败: %v", err)
	}

	report, err := Analyze(context.Background(), Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("Analyze 失败: %v", err)
	}

	wantNames := []string{list, blockA, blockB, idx}
	if got := itemNames(report.Items); !reflect.DeepEqual(got, wantNames) {
		t.Errorf("Items = %v，期望 %v", got, wantNames)
	}
	wantRels := []string{
		list,
		"dblock/" + blockA,
		"dblock/" + blockB,
		"dindex/" + idx,
	}
	if got := itemRels(report.Items); !reflect.DeepEqual(got, wantRels) {
		t.Errorf("Items Rel = %v，期望 %v", got, wantRels)
	}
	wantTypes := []Type{TypeList, TypeBlock, TypeBlock, TypeIndex}
	for i, item := range report.Items {
		if item.Type != wantTypes[i] {
			t.Errorf("Items[%d].Type = %q，期望 %q", i, item.Type, wantTypes[i])
		}
	}
	wantByType := map[string]int{"dlist": 1, "dblock": 2, "dindex": 1}
	if !reflect.DeepEqual(report.ByType, wantByType) {
		t.Errorf("ByType = %v，期望 %v", report.ByType, wantByType)
	}
	wantSize := int64(len("list-data") + len("aa") + len("bbbb") + len("iii"))
	if report.TotalSize != wantSize {
		t.Errorf("TotalSize = %d，期望 %d", report.TotalSize, wantSize)
	}
	if report.Recoverable != 1 {
		t.Errorf("Recoverable = %d，期望 1", report.Recoverable)
	}
	if report.BlockedReason == "" {
		t.Error("BlockedReason 为空，存在未记录 dlist 时应给出说明")
	}

	wantOtherRels := []string{
		"dblock/" + "task01_bad.dblock.zip",
		"dblock/" + blockName("task02", 'e'),
		"task01_notes.txt",
	}
	if got := itemRels(report.Others); !reflect.DeepEqual(got, wantOtherRels) {
		t.Errorf("Others Rel = %v，期望 %v", got, wantOtherRels)
	}
	wantOtherTypes := []Type{TypeBlock, TypeBlock, TypeOther}
	for i, item := range report.Others {
		if item.Type != wantOtherTypes[i] {
			t.Errorf("Others[%d].Type = %q，期望 %q", i, item.Type, wantOtherTypes[i])
		}
	}
	wantOthersSize := int64(len("loose-name") + len("other") + len("notes"))
	if report.OthersSize != wantOthersSize {
		t.Errorf("OthersSize = %d，期望 %d", report.OthersSize, wantOthersSize)
	}
	// ByType/TotalSize 只统计 Items，不能混入 Others。
	if _, ok := report.ByType["other"]; ok {
		t.Errorf("ByType 不应包含 other 键: %v", report.ByType)
	}
}

// TestAnalyzeRecordedNameInWrongDirIsOther 验证已记录名字的错位副本与放错
// 子目录的卷都进入 Others，而不是被当作已记录文件忽略。
func TestAnalyzeRecordedNameInWrongDirIsOther(t *testing.T) {
	target := t.TempDir()
	db := testDB(t)
	task := testTask("task01", target)

	recorded := blockName(task.ID, 'a')
	writeTestFile(t, target, recorded, "recorded")
	insertTestVolume(t, db, recorded, "blocks")

	// 同名副本放在 dindex/ 下（错误子目录），名字虽然已记录，磁盘副本仍是
	// 不属于本任务正式布局的文件。
	writeRawFile(t, filepath.Join(target, "dindex", recorded), "misplaced-copy")
	strayBlock := blockName(task.ID, 'b')
	writeRawFile(t, filepath.Join(target, strayBlock), "root-block")
	writeTestFile(t, target, "readme.txt", "hello")

	report, err := Analyze(context.Background(), Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("Analyze 失败: %v", err)
	}
	if len(report.Items) != 0 {
		t.Errorf("Items = %v，期望为空（正确位置的卷已记录）", itemNames(report.Items))
	}
	wantOthers := []string{
		"dindex/" + recorded,
		"readme.txt",
		strayBlock,
	}
	if got := itemRels(report.Others); !reflect.DeepEqual(got, wantOthers) {
		t.Errorf("Others = %v，期望 %v", got, wantOthers)
	}
	wantTypes := []Type{TypeBlock, TypeOther, TypeBlock}
	for i, item := range report.Others {
		if item.Type != wantTypes[i] {
			t.Errorf("Others[%d].Type = %q，期望 %q", i, item.Type, wantTypes[i])
		}
	}
	if report.TotalSize != 0 || report.Recoverable != 0 || report.BlockedReason != "" {
		t.Errorf("Items 为空时统计应为零值: %+v", report)
	}
	wantOthersSize := int64(len("misplaced-copy") + len("hello") + len("root-block"))
	if report.OthersSize != wantOthersSize {
		t.Errorf("OthersSize = %d，期望 %d", report.OthersSize, wantOthersSize)
	}
}

func TestAnalyzeEmptyAndMissingTarget(t *testing.T) {
	db := testDB(t)
	for name, target := range map[string]string{
		"空路径":   "",
		"目录不存在": filepath.Join(t.TempDir(), "missing"),
	} {
		t.Run(name, func(t *testing.T) {
			report, err := Analyze(context.Background(), Options{Task: testTask("task01", target), DB: db})
			if err != nil {
				t.Fatalf("Analyze 失败: %v", err)
			}
			if report.Items == nil || len(report.Items) != 0 {
				t.Errorf("Items = %v，期望空切片", report.Items)
			}
			if report.Others == nil || len(report.Others) != 0 {
				t.Errorf("Others = %v，期望空切片", report.Others)
			}
			if report.TotalSize != 0 || report.OthersSize != 0 || report.Recoverable != 0 || report.BlockedReason != "" {
				t.Errorf("Report = %+v，期望零值统计", report)
			}
			for _, typ := range []string{"dlist", "dblock", "dindex"} {
				if report.ByType[typ] != 0 {
					t.Errorf("ByType[%q] = %d，期望 0", typ, report.ByType[typ])
				}
			}
		})
	}
}

func TestAnalyzeTargetIsFile(t *testing.T) {
	target := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatalf("创建测试文件失败: %v", err)
	}
	_, err := Analyze(context.Background(), Options{Task: testTask("task01", target)})
	if err == nil {
		t.Fatal("目标路径是普通文件时应返回错误")
	}
}

func TestAnalyzeNilDBTreatsAllAsUnrecorded(t *testing.T) {
	target := t.TempDir()
	task := testTask("task01", target)
	block := blockName(task.ID, 'a')
	list := listName(task.ID, "20261210_030000")
	writeTestFile(t, target, block, "block")
	writeTestFile(t, target, list, "list")

	report, err := Analyze(context.Background(), Options{Task: task, DB: nil})
	if err != nil {
		t.Fatalf("Analyze 失败: %v", err)
	}
	if got := itemNames(report.Items); !reflect.DeepEqual(got, []string{list, block}) {
		t.Errorf("Items = %v，期望 [%s %s]", got, list, block)
	}
	if report.Recoverable != 1 || report.BlockedReason == "" {
		t.Errorf("DB 为 nil 时未记录 dlist 应触发保护: %+v", report)
	}
}

// ------------------------------- Cleanup ---------------------------------

func TestCleanupProtectedByUnrecordedList(t *testing.T) {
	target := t.TempDir()
	task := testTask("task01", target)
	block := blockName(task.ID, 'a')
	list := listName(task.ID, "20261210_030000")
	blockPath := writeTestFile(t, target, block, "block")
	listPath := writeTestFile(t, target, list, "list")

	for name, db := range map[string]*index.DB{
		"空索引库":  testDB(t),
		"索引库缺失": nil,
	} {
		t.Run(name, func(t *testing.T) {
			result, err := Cleanup(context.Background(), CleanupOptions{
				Task:  task,
				DB:    db,
				Mode:  ModeQuarantine,
				Names: []string{block}, // 即使只点名 dblock，也必须整体拒绝
			})
			if !errors.Is(err, ErrProtected) {
				t.Fatalf("err = %v，期望 ErrProtected", err)
			}
			if result.Quarantined != 0 || result.Deleted != 0 || result.Bytes != 0 {
				t.Errorf("Result = %+v，受保护时不应处理任何文件", result)
			}
			mustExist(t, blockPath)
			mustExist(t, listPath)
			if dirs := orphanDirs(t, target); len(dirs) != 0 {
				t.Errorf("受保护时不应创建隔离目录，实际 %v", dirs)
			}
		})
	}
}

func TestCleanupAllowProtectedQuarantinesList(t *testing.T) {
	target := t.TempDir()
	db := testDB(t)
	task := testTask("task01", target)
	block := blockName(task.ID, 'a')
	list := listName(task.ID, "20261210_030000")
	blockPath := writeTestFile(t, target, block, "block")
	listPath := writeTestFile(t, target, list, "list")

	// 未显式允许时仍然整体拒绝。
	if _, err := Cleanup(context.Background(), CleanupOptions{
		Task: task, DB: db, Mode: ModeQuarantine,
	}); !errors.Is(err, ErrProtected) {
		t.Fatalf("默认应返回 ErrProtected，实际 %v", err)
	}
	mustExist(t, blockPath)
	mustExist(t, listPath)

	fixed := time.Date(2026, 12, 10, 15, 4, 5, 0, time.Local)
	result, err := Cleanup(context.Background(), CleanupOptions{
		Task:           task,
		DB:             db,
		Mode:           ModeQuarantine,
		AllowProtected: true,
		Now:            func() time.Time { return fixed },
	})
	if err != nil {
		t.Fatalf("AllowProtected 清理失败: %v", err)
	}
	wantDir := filepath.Join(target, "orphan-20261210_150405")
	if result.QuarantineDir != wantDir {
		t.Errorf("QuarantineDir = %q，期望 %q", result.QuarantineDir, wantDir)
	}
	if result.Quarantined != 2 {
		t.Errorf("Quarantined = %d，期望 2（dlist + dblock）", result.Quarantined)
	}
	mustNotExist(t, volume.Path(target, block))
	mustNotExist(t, listPath)
	mustExist(t, filepath.Join(wantDir, volume.DirBlocks, block))
	mustExist(t, filepath.Join(wantDir, list))

	// dlist 已隔离，再次分析时不再有可恢复版本。
	report, err := Analyze(context.Background(), Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("Analyze 失败: %v", err)
	}
	if report.Recoverable != 0 || report.BlockedReason != "" {
		t.Errorf("隔离 dlist 后不应再受保护: %+v", report)
	}
}

func TestCleanupAllowProtectedDeletesNamedList(t *testing.T) {
	target := t.TempDir()
	db := testDB(t)
	task := testTask("task01", target)
	block := blockName(task.ID, 'a')
	list := listName(task.ID, "20261210_030000")
	blockPath := writeTestFile(t, target, block, "block")
	listPath := writeTestFile(t, target, list, "list")

	result, err := Cleanup(context.Background(), CleanupOptions{
		Task:           task,
		DB:             db,
		Mode:           ModeDelete,
		Names:          []string{list},
		AllowProtected: true,
	})
	if err != nil {
		t.Fatalf("AllowProtected 删除失败: %v", err)
	}
	if result.Deleted != 1 || result.Quarantined != 0 {
		t.Errorf("Result = %+v，期望只删除 dlist", result)
	}
	mustNotExist(t, listPath)
	mustExist(t, blockPath)
}

func TestCleanupQuarantineAndRepeat(t *testing.T) {
	target := t.TempDir()
	db := testDB(t)
	task := testTask("task01", target)
	blockA := blockName(task.ID, 'a')
	blockB := blockName(task.ID, 'b')
	idx := indexName(task.ID, 'c')
	writeTestFile(t, target, blockA, "aaaa")
	writeTestFile(t, target, blockB, "bb")
	writeTestFile(t, target, idx, "ccc")

	fixed := time.Date(2026, 12, 10, 15, 4, 5, 0, time.Local)
	result, err := Cleanup(context.Background(), CleanupOptions{
		Task: task,
		DB:   db,
		Mode: ModeQuarantine,
		Now:  func() time.Time { return fixed },
	})
	if err != nil {
		t.Fatalf("Cleanup 失败: %v", err)
	}
	wantDir := filepath.Join(target, "orphan-20261210_150405")
	if result.QuarantineDir != wantDir {
		t.Errorf("QuarantineDir = %q，期望 %q", result.QuarantineDir, wantDir)
	}
	if strings.HasPrefix(filepath.Base(wantDir), ".") {
		t.Errorf("隔离目录名不应带前导点: %q", filepath.Base(wantDir))
	}
	if result.Quarantined != 3 {
		t.Errorf("Quarantined = %d，期望 3", result.Quarantined)
	}
	if wantBytes := int64(len("aaaa") + len("bb") + len("ccc")); result.Bytes != wantBytes {
		t.Errorf("Bytes = %d，期望 %d", result.Bytes, wantBytes)
	}
	if len(result.Skipped) != 0 {
		t.Errorf("Skipped = %v，期望为空", result.Skipped)
	}
	for _, name := range []string{blockA, blockB} {
		mustNotExist(t, volume.Path(target, name))
		mustExist(t, filepath.Join(wantDir, volume.DirBlocks, name))
	}
	mustNotExist(t, volume.Path(target, idx))
	mustExist(t, filepath.Join(wantDir, volume.DirIndexes, idx))

	// 再调用一次：文件都已不在顶层，应返回 ErrNothingToClean。
	result2, err := Cleanup(context.Background(), CleanupOptions{
		Task: task,
		DB:   db,
		Mode: ModeQuarantine,
		Now:  func() time.Time { return fixed },
	})
	if !errors.Is(err, ErrNothingToClean) {
		t.Fatalf("第二次 err = %v，期望 ErrNothingToClean", err)
	}
	if result2.Quarantined != 0 || result2.Deleted != 0 || result2.Bytes != 0 {
		t.Errorf("第二次 Result = %+v，期望零值", result2)
	}
	if dirs := orphanDirs(t, target); !reflect.DeepEqual(dirs, []string{filepath.Base(wantDir)}) {
		t.Errorf("隔离目录 = %v，期望只有 %s", dirs, filepath.Base(wantDir))
	}
}

func TestCleanupQuarantineDirCollision(t *testing.T) {
	target := t.TempDir()
	task := testTask("task01", target)
	block := blockName(task.ID, 'a')
	writeTestFile(t, target, block, "block")

	fixed := time.Date(2026, 12, 10, 15, 4, 5, 0, time.Local)
	base := filepath.Join(target, "orphan-20261210_150405")
	for _, dir := range []string{base, base + "_2"} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatalf("创建预置隔离目录失败: %v", err)
		}
	}

	result, err := Cleanup(context.Background(), CleanupOptions{
		Task: task,
		Mode: ModeQuarantine,
		Now:  func() time.Time { return fixed },
	})
	if err != nil {
		t.Fatalf("Cleanup 失败: %v", err)
	}
	wantDir := base + "_3"
	if result.QuarantineDir != wantDir {
		t.Errorf("QuarantineDir = %q，期望 %q", result.QuarantineDir, wantDir)
	}
	mustExist(t, filepath.Join(wantDir, volume.DirBlocks, block))
}

func TestCleanupDelete(t *testing.T) {
	target := t.TempDir()
	db := testDB(t)
	task := testTask("task01", target)
	block := blockName(task.ID, 'a')
	idx := indexName(task.ID, 'b')
	writeTestFile(t, target, block, "aaaa")
	writeTestFile(t, target, idx, "bb")

	result, err := Cleanup(context.Background(), CleanupOptions{Task: task, DB: db, Mode: ModeDelete})
	if err != nil {
		t.Fatalf("Cleanup 失败: %v", err)
	}
	if result.Deleted != 2 || result.Quarantined != 0 {
		t.Errorf("Result = %+v，期望删除 2 个文件", result)
	}
	if wantBytes := int64(len("aaaa") + len("bb")); result.Bytes != wantBytes {
		t.Errorf("Bytes = %d，期望 %d", result.Bytes, wantBytes)
	}
	if result.QuarantineDir != "" {
		t.Errorf("删除模式不应设置 QuarantineDir，实际 %q", result.QuarantineDir)
	}
	mustNotExist(t, volume.Path(target, block))
	mustNotExist(t, volume.Path(target, idx))

	if _, err := Cleanup(context.Background(), CleanupOptions{Task: task, DB: db, Mode: ModeDelete}); !errors.Is(err, ErrNothingToClean) {
		t.Fatalf("第二次 err = %v，期望 ErrNothingToClean", err)
	}
}

func TestCleanupNamesSubsetAndSkipped(t *testing.T) {
	target := t.TempDir()
	db := testDB(t)
	task := testTask("task01", target)

	unrecordedBlock := blockName(task.ID, 'a')
	selectedIndex := indexName(task.ID, 'b')
	recordedBlock := blockName(task.ID, 'c')
	recordedList := listName(task.ID, "20261210_040000")
	otherTask := blockName("task02", 'd')
	missing := blockName(task.ID, 'e')
	invalid := "task01_not-a-volume.dblock"

	writeTestFile(t, target, unrecordedBlock, "unrecorded")
	writeTestFile(t, target, selectedIndex, "selected")
	writeTestFile(t, target, recordedBlock, "recorded")
	writeTestFile(t, target, recordedList, "recorded-list")
	writeTestFile(t, target, otherTask, "other")
	insertTestVolume(t, db, recordedBlock, "blocks")
	insertTestVolume(t, db, recordedList, "files")

	names := []string{selectedIndex, recordedBlock, recordedList, otherTask, missing, invalid}
	result, err := Cleanup(context.Background(), CleanupOptions{
		Task:  task,
		DB:    db,
		Mode:  ModeQuarantine,
		Names: names,
	})
	if err != nil {
		t.Fatalf("Cleanup 失败: %v", err)
	}
	if result.Quarantined != 1 || result.Deleted != 0 {
		t.Errorf("Result = %+v，期望只隔离 1 个文件", result)
	}
	wantSkipped := []string{recordedBlock, recordedList, otherTask, missing, invalid}
	if !reflect.DeepEqual(result.Skipped, wantSkipped) {
		t.Errorf("Skipped = %v，期望 %v", result.Skipped, wantSkipped)
	}
	mustNotExist(t, volume.Path(target, selectedIndex))
	if dirs := orphanDirs(t, target); len(dirs) != 1 {
		t.Fatalf("隔离目录 = %v，期望 1 个", dirs)
	}
	mustExist(t, filepath.Join(target, filepath.Join(orphanDirs(t, target)[0]), volume.DirIndexes, selectedIndex))

	// 未点名的未记录卷必须保留。
	mustExist(t, volume.Path(target, unrecordedBlock))
	mustExist(t, volume.Path(target, recordedBlock))
	mustExist(t, volume.Path(target, recordedList))
	mustExist(t, volume.Path(target, otherTask))
}

func TestCleanupUnknownMode(t *testing.T) {
	target := t.TempDir()
	task := testTask("task01", target)
	writeTestFile(t, target, blockName(task.ID, 'a'), "block")

	_, err := Cleanup(context.Background(), CleanupOptions{Task: task, Mode: CleanupMode("shred")})
	if err == nil {
		t.Fatal("未知清理模式应返回错误")
	}
	if errors.Is(err, ErrProtected) || errors.Is(err, ErrNothingToClean) {
		t.Errorf("未知清理模式不应返回业务哨兵错误: %v", err)
	}
}

func TestCleanupMissingTarget(t *testing.T) {
	task := testTask("task01", filepath.Join(t.TempDir(), "missing"))
	_, err := Cleanup(context.Background(), CleanupOptions{Task: task, Mode: ModeQuarantine})
	if !errors.Is(err, ErrNothingToClean) {
		t.Fatalf("err = %v，期望 ErrNothingToClean", err)
	}
}

func TestCleanupNilDBWithoutList(t *testing.T) {
	target := t.TempDir()
	task := testTask("task01", target)
	block := blockName(task.ID, 'a')
	writeTestFile(t, target, block, "block")

	result, err := Cleanup(context.Background(), CleanupOptions{Task: task, DB: nil, Mode: ModeDelete})
	if err != nil {
		t.Fatalf("Cleanup 失败: %v", err)
	}
	if result.Deleted != 1 {
		t.Errorf("Deleted = %d，期望 1", result.Deleted)
	}
	mustNotExist(t, volume.Path(target, block))
}

func TestCleanupCancelledContext(t *testing.T) {
	target := t.TempDir()
	task := testTask("task01", target)
	writeTestFile(t, target, blockName(task.ID, 'a'), "block")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Cleanup(ctx, CleanupOptions{Task: task, Mode: ModeQuarantine})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v，期望 context.Canceled", err)
	}
}

// ------------------------------ Others 清理 -------------------------------

// TestCleanupOthersOnlyLeavesItems 验证只点名 Others 时绝不顺带处理未记录卷。
func TestCleanupOthersOnlyLeavesItems(t *testing.T) {
	target := t.TempDir()
	db := testDB(t)
	task := testTask("task01", target)
	block := blockName(task.ID, 'a')
	writeTestFile(t, target, block, "block")
	writeTestFile(t, target, "notes.txt", "notes")

	result, err := Cleanup(context.Background(), CleanupOptions{
		Task:   task,
		DB:     db,
		Mode:   ModeQuarantine,
		Others: []string{"notes.txt"},
	})
	if err != nil {
		t.Fatalf("Cleanup 失败: %v", err)
	}
	if result.Quarantined != 1 || result.Deleted != 0 {
		t.Errorf("Result = %+v，期望只隔离 1 个文件", result)
	}
	mustExist(t, volume.Path(target, block))
	mustNotExist(t, filepath.Join(target, "notes.txt"))
	dirs := orphanDirs(t, target)
	if len(dirs) != 1 {
		t.Fatalf("隔离目录 = %v，期望 1 个", dirs)
	}
	mustExist(t, filepath.Join(target, dirs[0], "notes.txt"))
}

// TestCleanupOthersOnlyNotProtectedByDlist 验证只清理 Others 时不因未记录 dlist
// 被 ErrProtected 拒绝。
func TestCleanupOthersOnlyNotProtectedByDlist(t *testing.T) {
	target := t.TempDir()
	db := testDB(t)
	task := testTask("task01", target)
	list := listName(task.ID, "20261210_030000")
	writeTestFile(t, target, list, "list")
	writeTestFile(t, target, "stray.bin", "stray")

	report, err := Analyze(context.Background(), Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("Analyze 失败: %v", err)
	}
	if report.Recoverable != 1 {
		t.Fatalf("Recoverable = %d，期望 1", report.Recoverable)
	}

	result, err := Cleanup(context.Background(), CleanupOptions{
		Task:   task,
		DB:     db,
		Mode:   ModeDelete,
		Others: []string{"stray.bin"},
	})
	if err != nil {
		t.Fatalf("只清理 Others 不应受 dlist 保护: %v", err)
	}
	if result.Deleted != 1 {
		t.Errorf("Deleted = %d，期望 1", result.Deleted)
	}
	mustExist(t, volume.Path(target, list))
	mustNotExist(t, filepath.Join(target, "stray.bin"))
}

// TestCleanupOthersQuarantineKeepsLayout 验证 Others 隔离保留相对目录结构。
func TestCleanupOthersQuarantineKeepsLayout(t *testing.T) {
	target := t.TempDir()
	db := testDB(t)
	task := testTask("task01", target)
	writeTestFile(t, target, "notes.txt", "notes")
	writeRawFile(t, filepath.Join(target, volume.DirBlocks, "ignore.bin"), "ignored")
	writeRawFile(t, filepath.Join(target, volume.DirIndexes, "custom.dat"), "custom")

	report, err := Analyze(context.Background(), Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("Analyze 失败: %v", err)
	}
	wantRels := []string{
		"dblock/ignore.bin",
		"dindex/custom.dat",
		"notes.txt",
	}
	if got := itemRels(report.Others); !reflect.DeepEqual(got, wantRels) {
		t.Fatalf("Others = %v，期望 %v", got, wantRels)
	}

	fixed := time.Date(2026, 12, 10, 15, 4, 5, 0, time.Local)
	result, err := Cleanup(context.Background(), CleanupOptions{
		Task:   task,
		DB:     db,
		Mode:   ModeQuarantine,
		Others: wantRels,
		Now:    func() time.Time { return fixed },
	})
	if err != nil {
		t.Fatalf("Cleanup 失败: %v", err)
	}
	if result.Quarantined != 3 {
		t.Errorf("Quarantined = %d，期望 3", result.Quarantined)
	}
	wantDir := filepath.Join(target, "orphan-20261210_150405")
	if result.QuarantineDir != wantDir {
		t.Errorf("QuarantineDir = %q，期望 %q", result.QuarantineDir, wantDir)
	}
	mustExist(t, filepath.Join(wantDir, volume.DirBlocks, "ignore.bin"))
	mustExist(t, filepath.Join(wantDir, volume.DirIndexes, "custom.dat"))
	mustExist(t, filepath.Join(wantDir, "notes.txt"))
	mustNotExist(t, filepath.Join(target, volume.DirBlocks, "ignore.bin"))
	mustNotExist(t, filepath.Join(target, volume.DirIndexes, "custom.dat"))
}

// TestCleanupOthersUnknownRelSkipped 验证客户端传来的未知 rel（含路径穿越）
// 一律跳过，不触碰任何客户端拼接的路径。
func TestCleanupOthersUnknownRelSkipped(t *testing.T) {
	target := t.TempDir()
	db := testDB(t)
	task := testTask("task01", target)
	writeTestFile(t, target, "stray.bin", "stray")
	writeTestFile(t, target, "escape.bin", "escape")

	_, err := Cleanup(context.Background(), CleanupOptions{
		Task:   task,
		DB:     db,
		Mode:   ModeDelete,
		Others: []string{"../escape.bin", "missing.bin"},
	})
	if !errors.Is(err, ErrNothingToClean) {
		t.Fatalf("err = %v，期望 ErrNothingToClean", err)
	}
	mustExist(t, filepath.Join(target, "escape.bin"))
	mustExist(t, filepath.Join(target, "stray.bin"))

	// 混入一个真实 Others 时只处理它，未知 rel 仍进 Skipped。
	result, err := Cleanup(context.Background(), CleanupOptions{
		Task:   task,
		DB:     db,
		Mode:   ModeDelete,
		Others: []string{"stray.bin", "../escape.bin", "missing.bin"},
	})
	if err != nil {
		t.Fatalf("Cleanup 失败: %v", err)
	}
	if result.Deleted != 1 {
		t.Errorf("Deleted = %d，期望 1", result.Deleted)
	}
	wantSkipped := []string{"../escape.bin", "missing.bin"}
	if !reflect.DeepEqual(result.Skipped, wantSkipped) {
		t.Errorf("Skipped = %v，期望 %v", result.Skipped, wantSkipped)
	}
	mustNotExist(t, filepath.Join(target, "stray.bin"))
	mustExist(t, filepath.Join(target, "escape.bin"))
}

// TestCleanupNamesAndOthersTogether 验证点名 Items 时可同时带 Others。
func TestCleanupNamesAndOthersTogether(t *testing.T) {
	target := t.TempDir()
	db := testDB(t)
	task := testTask("task01", target)
	block := blockName(task.ID, 'a')
	untouched := indexName(task.ID, 'b')
	writeTestFile(t, target, block, "block")
	writeTestFile(t, target, untouched, "index")
	writeTestFile(t, target, "stray.bin", "stray")

	result, err := Cleanup(context.Background(), CleanupOptions{
		Task:   task,
		DB:     db,
		Mode:   ModeDelete,
		Names:  []string{block},
		Others: []string{"stray.bin"},
	})
	if err != nil {
		t.Fatalf("Cleanup 失败: %v", err)
	}
	if result.Deleted != 2 {
		t.Errorf("Deleted = %d，期望 2（点名卷 + Other）", result.Deleted)
	}
	mustNotExist(t, volume.Path(target, block))
	mustNotExist(t, filepath.Join(target, "stray.bin"))
	mustExist(t, volume.Path(target, untouched))
}

// TestAnalyzeTreatsLegacyCorruptFilesAsOthers 验证 xxx.corrupt-时间戳 这类
// 文件名不再特殊忽略：后缀不匹配正式卷，按当前普通文件规则进入 Others。
func TestAnalyzeTreatsLegacyCorruptFilesAsOthers(t *testing.T) {
	target := t.TempDir()
	db := testDB(t)
	task := testTask("task01", target)

	writeTestFile(t, target, listName(task.ID, "20261210_030000")+".corrupt-20261210_030000", "list")
	writeRawFile(t, filepath.Join(target, volume.DirBlocks,
		blockName(task.ID, 'a')+".corrupt-20261210_030000"), "block")
	writeRawFile(t, filepath.Join(target, volume.DirIndexes,
		indexName(task.ID, 'b')+".corrupt-20261210_030000"), "index")
	writeTestFile(t, target, "notes.txt.corrupt-20261210_030000", "notes")

	report, err := Analyze(context.Background(), Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("Analyze 失败: %v", err)
	}
	if len(report.Items) != 0 {
		t.Errorf("非本任务正式卷不应进入 Items: %v", itemRels(report.Items))
	}
	if len(report.Others) != 4 {
		t.Fatalf("Others = %v，期望 4 个普通文件", itemRels(report.Others))
	}
	for _, item := range report.Others {
		if item.Type != TypeOther {
			t.Errorf("Others 项 %s 类型 = %q，期望 %q", item.Rel, item.Type, TypeOther)
		}
	}
	if report.TotalSize != 0 {
		t.Errorf("TotalSize = %d，期望 0（只统计 Items）", report.TotalSize)
	}
	if report.OthersSize == 0 {
		t.Error("OthersSize 应统计这些文件的大小")
	}
}
