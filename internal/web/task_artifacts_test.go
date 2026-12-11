package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"autobackup/internal/config"
	"autobackup/internal/fsutil"
	"autobackup/internal/repairjob"
	"autobackup/internal/restorejob"
)

func writeTestFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatalf("写入测试文件 %s 失败: %v", path, err)
	}
}

func TestIsTaskIndexFile(t *testing.T) {
	cases := []struct {
		name string
		file string
		want bool
	}{
		{name: "索引库", file: "alpha.db", want: true},
		{name: "WAL", file: "alpha.db-wal", want: true},
		{name: "SHM", file: "alpha.db-shm", want: true},
		{name: "journal", file: "alpha.db-journal", want: true},
		{name: "备份", file: "alpha.db.bak-20260101_010203", want: true},
		{name: "重建临时库", file: ".alpha.rebuild-0123456789abcdef.db", want: true},
		{name: "重建回退作业名", file: ".alpha.rebuild-job-1765000000000000000.db", want: true},
		{name: "相邻任务索引", file: "alpha.db2.db", want: false},
		{name: "相邻任务 WAL", file: "alpha.db2.db-wal", want: false},
		{name: "其他任务索引", file: "beta.db", want: false},
		{name: "带点后缀", file: "alpha.dbx", want: false},
		{name: "其他任务重建库", file: ".alpha.rebuild-.rebuild-x.db", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTaskIndexFile(tc.file, "alpha"); got != tc.want {
				t.Fatalf("isTaskIndexFile(%q, alpha) = %v，期望 %v", tc.file, got, tc.want)
			}
		})
	}
}

func TestValidateTaskDataRemoval(t *testing.T) {
	dataDir := t.TempDir()
	root := t.TempDir()
	target := filepath.Join(root, "backup")
	writeTestFile(t, filepath.Join(target, "keep.txt"))

	base := config.Task{ID: "alpha", TargetPath: target}
	if _, err := validateTaskDataRemoval(base, dataDir, []config.Task{base}); err != nil {
		t.Fatalf("普通目标目录应允许删除: %v", err)
	}

	shared := base
	shared.ID = "beta"
	if _, err := validateTaskDataRemoval(base, dataDir, []config.Task{base, shared}); err == nil {
		t.Error("共用目标目录应拒绝删除")
	}

	withSource := base
	withSource.SourcePath = filepath.Join(target, "source")
	if _, err := validateTaskDataRemoval(withSource, dataDir, []config.Task{withSource}); err == nil {
		t.Error("目标目录包含源目录时应拒绝删除")
	}

	insideData := base
	insideData.TargetPath = filepath.Join(dataDir, "backup")
	if _, err := validateTaskDataRemoval(insideData, dataDir, []config.Task{insideData}); err == nil {
		t.Error("目标目录位于数据目录内时应拒绝删除")
	}

	volumeRoot := filepath.VolumeName(target) + string(filepath.Separator)
	rootTask := base
	rootTask.TargetPath = volumeRoot
	if _, err := validateTaskDataRemoval(rootTask, dataDir, []config.Task{rootTask}); err == nil {
		t.Error("文件系统根目录应拒绝删除")
	}
}

func TestValidateTaskDataRemovalNestedOverlaps(t *testing.T) {
	dataDir := t.TempDir()
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "backup", "keep.txt"))

	// A 的目标是 root，B 的目标是 root/B：删除任一方都必须拒绝。
	parent := config.Task{ID: "a", TargetPath: root}
	child := config.Task{ID: "b", TargetPath: filepath.Join(root, "B")}
	if _, err := validateTaskDataRemoval(parent, dataDir, []config.Task{parent, child}); err == nil {
		t.Error("目标目录包含其他任务目标目录时应拒绝删除")
	}
	if _, err := validateTaskDataRemoval(child, dataDir, []config.Task{parent, child}); err == nil {
		t.Error("目标目录位于其他任务目标目录内时应拒绝删除")
	}

	// 其他任务的源目录嵌套在待删除目标内、或包含待删除目标，都必须拒绝。
	sourceNested := config.Task{ID: "c", TargetPath: filepath.Join(t.TempDir(), "backup"), SourcePath: filepath.Join(root, "source")}
	if _, err := validateTaskDataRemoval(parent, dataDir, []config.Task{parent, sourceNested}); err == nil {
		t.Error("目标目录包含其他任务源目录时应拒绝删除")
	}
	sourceParent := config.Task{ID: "d", TargetPath: filepath.Join(t.TempDir(), "backup"), SourcePath: root}
	if _, err := validateTaskDataRemoval(child, dataDir, []config.Task{child, sourceParent}); err == nil {
		t.Error("目标目录位于其他任务源目录内时应拒绝删除")
	}

	// 目标目录位于自己的源目录内：无法区分备份数据与源数据，必须拒绝。
	insideSource := config.Task{ID: "e", SourcePath: root, TargetPath: filepath.Join(root, "backup")}
	if _, err := validateTaskDataRemoval(insideSource, dataDir, []config.Task{insideSource}); err == nil {
		t.Error("目标目录位于源目录内时应拒绝删除")
	}
}

func TestValidateTaskDataRemovalSymlink(t *testing.T) {
	dataDir := t.TempDir()
	root := t.TempDir()
	realDir := filepath.Join(root, "real")
	writeTestFile(t, filepath.Join(realDir, "keep.txt"))
	link := filepath.Join(root, "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Skipf("当前环境无法创建符号链接: %v", err)
	}

	// 符号链接目标与其他任务的真实目录相同：解析后必须拒绝。
	linkTask := config.Task{ID: "link", TargetPath: link}
	realTask := config.Task{ID: "real", TargetPath: realDir}
	if _, err := validateTaskDataRemoval(linkTask, dataDir, []config.Task{linkTask, realTask}); err == nil {
		t.Fatal("符号链接解析后与其他任务目标重叠，应拒绝删除")
	}

	// 父级符号链接同样要解析：link/child 与 real/child 是同一位置。
	writeTestFile(t, filepath.Join(realDir, "child", "keep.txt"))
	parentLinkTask := config.Task{ID: "link-child", TargetPath: filepath.Join(link, "child")}
	realChildTask := config.Task{ID: "real-child", TargetPath: filepath.Join(realDir, "child")}
	if _, err := validateTaskDataRemoval(parentLinkTask, dataDir, []config.Task{parentLinkTask, realChildTask}); err == nil {
		t.Fatal("父级符号链接解析后与其他任务目标重叠，应拒绝删除")
	}

	// 无冲突时返回真实路径，删除应使用它而不是链接本身。
	resolved, err := validateTaskDataRemoval(linkTask, dataDir, []config.Task{linkTask})
	if err != nil {
		t.Fatalf("无冲突的符号链接目标应允许删除: %v", err)
	}
	if !strings.EqualFold(filepath.Clean(resolved), filepath.Clean(realDir)) {
		t.Errorf("解析后的删除路径 = %q，期望真实目录 %q", resolved, realDir)
	}

	// 不存在的子目录：解析已存在的符号链接父级后再拼接剩余部分。
	missing := config.Task{ID: "missing", TargetPath: filepath.Join(link, "later")}
	resolved, err = validateTaskDataRemoval(missing, dataDir, []config.Task{missing})
	if err != nil {
		t.Fatalf("父级可解析的不存在目标应允许删除: %v", err)
	}
	want := filepath.Join(realDir, "later")
	if !strings.EqualFold(filepath.Clean(resolved), filepath.Clean(want)) {
		t.Errorf("不存在的目标解析结果 = %q，期望 %q", resolved, want)
	}
}

func TestDeleteTaskWithData(t *testing.T) {
	env := newTaskEnv(t)
	env.server.dataDir = t.TempDir()
	source := t.TempDir()
	target := filepath.Join(t.TempDir(), "backup")
	writeTestFile(t, filepath.Join(target, "alpha_20260101_010203.zip"))
	writeTestFile(t, filepath.Join(target, ".tmp", "alpha_volume.tmp"))
	writeTestFile(t, filepath.Join(env.server.dataDir, "index", "alpha.db"))
	writeTestFile(t, filepath.Join(env.server.dataDir, "index", "alpha.db-wal"))
	writeTestFile(t, filepath.Join(env.server.dataDir, "index", "alpha.db.bak-20260101_010203"))
	writeTestFile(t, filepath.Join(env.server.dataDir, "index", ".alpha.rebuild-0123456789abcdef.db"))
	// 任务 alpha.db2 的索引不能被任务 alpha 的删除操作误删。
	otherIndex := filepath.Join(env.server.dataDir, "index", "alpha.db2.db")
	writeTestFile(t, otherIndex)

	rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks",
		sampleTask("alpha", source, target))
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建任务状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}

	rec = doJSONRequest(t, env.server, http.MethodDelete, "/api/tasks/alpha?delete_data=1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE 状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	var body deleteTaskBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析删除响应失败: %v，响应 %s", err, rec.Body.String())
	}
	if !body.OK || !body.DataRemoved {
		t.Errorf("删除结果 = %+v，期望 data_removed=true", body)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Error("备份目录未整体删除")
	}
	if _, err := os.Stat(filepath.Join(env.server.dataDir, "index", "alpha.db")); !os.IsNotExist(err) {
		t.Error("索引库未删除")
	}
	if _, err := os.Stat(otherIndex); err != nil {
		t.Errorf("相邻任务 alpha.db2 的索引不应被删除: %v", err)
	}
}

func TestDeleteTaskKeepsDataByDefault(t *testing.T) {
	env := newTaskEnv(t)
	env.server.dataDir = t.TempDir()
	source := t.TempDir()
	target := t.TempDir()
	writeTestFile(t, filepath.Join(target, "alpha_20260101_010203.zip"))
	writeTestFile(t, filepath.Join(env.server.dataDir, "index", "alpha.db"))

	rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks",
		sampleTask("alpha", source, target))
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建任务状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	rec = doJSONRequest(t, env.server, http.MethodDelete, "/api/tasks/alpha", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE 状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(target, "alpha_20260101_010203.zip")); err != nil {
		t.Errorf("未勾选删除数据时备份文件应保留: %v", err)
	}
	if _, err := os.Stat(filepath.Join(env.server.dataDir, "index", "alpha.db")); err != nil {
		t.Errorf("未勾选删除数据时索引库应保留: %v", err)
	}
}

func TestDeleteTaskRejectsWhenTaskLocked(t *testing.T) {
	env := newTaskEnv(t)
	env.server.dataDir = t.TempDir()
	source := t.TempDir()
	target := t.TempDir()

	rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks",
		sampleTask("alpha", source, target))
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建任务状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}

	lock, err := fsutil.NewLock(filepath.Join(env.server.dataDir, "locks", "alpha.lock"))
	if err != nil {
		t.Fatalf("创建任务锁失败: %v", err)
	}
	if err := lock.Lock(); err != nil {
		t.Fatalf("获取任务锁失败: %v", err)
	}
	defer func() {
		_ = lock.Unlock()
		_ = lock.Close()
	}()

	rec = doJSONRequest(t, env.server, http.MethodDelete, "/api/tasks/alpha?delete_data=1", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("任务锁被占用时状态码 = %d，期望 409，响应 %s", rec.Code, rec.Body.String())
	}
	if _, err := env.store.GetTask(t.Context(), "alpha"); err != nil {
		t.Errorf("拒绝删除后任务应保留: %v", err)
	}
}

func TestDeleteTaskRejectsActiveManagerJobs(t *testing.T) {
	t.Run("恢复作业", func(t *testing.T) {
		env := newTaskEnv(t)
		env.server.dataDir = t.TempDir()
		source := t.TempDir()
		target := filepath.Join(t.TempDir(), "backup")
		writeTestFile(t, filepath.Join(target, "alpha_20260101_010203.zip"))
		rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks",
			sampleTask("alpha", source, target))
		if rec.Code != http.StatusCreated {
			t.Fatalf("创建任务状态码 = %d，响应 %s", rec.Code, rec.Body.String())
		}

		manager := restorejob.New(restorejob.Options{DataDir: env.server.dataDir, Store: env.store})
		env.server.restore = manager
		if _, _, err := manager.Submit(restorejob.SubmitRequest{
			TaskID:    "alpha",
			TargetDir: filepath.Join(t.TempDir(), "restore"),
		}); err != nil {
			t.Fatalf("提交恢复作业失败: %v", err)
		}
		rec = doJSONRequest(t, env.server, http.MethodDelete, "/api/tasks/alpha?delete_data=1", nil)
		if rec.Code != http.StatusConflict {
			t.Fatalf("存在排队恢复作业时状态码 = %d，期望 409，响应 %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("校验作业", func(t *testing.T) {
		env := newTaskEnv(t)
		env.server.dataDir = t.TempDir()
		source := t.TempDir()
		target := t.TempDir()
		dto := sampleTask("inc", source, target)
		dto.Type = config.TaskTypeIncremental
		rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks", dto)
		if rec.Code != http.StatusCreated {
			t.Fatalf("创建任务状态码 = %d，响应 %s", rec.Code, rec.Body.String())
		}
		if _, err := env.store.GetTask(t.Context(), "inc"); err != nil {
			t.Fatalf("读取任务失败: %v", err)
		}

		manager := repairjob.New(repairjob.Options{DataDir: env.server.dataDir, Store: env.store})
		env.server.repair = manager
		if _, err := manager.SubmitRequest(repairjob.SubmitRequest{
			TaskID: "inc",
			Mode:   repairjob.ModeVerify,
		}); err != nil {
			t.Fatalf("提交校验作业失败: %v", err)
		}
		rec = doJSONRequest(t, env.server, http.MethodDelete, "/api/tasks/inc?delete_data=1", nil)
		if rec.Code != http.StatusConflict {
			t.Fatalf("存在排队校验作业时状态码 = %d，期望 409，响应 %s", rec.Code, rec.Body.String())
		}
	})
}

func TestDeleteTaskWarningsClearDataRemoved(t *testing.T) {
	env := newTaskEnv(t)
	// 不配置数据目录：索引库无法清理，必须返回 warning 且不得声称数据已删干净。
	source := t.TempDir()
	target := filepath.Join(t.TempDir(), "backup")
	writeTestFile(t, filepath.Join(target, "alpha_20260101_010203.zip"))

	rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks",
		sampleTask("alpha", source, target))
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建任务状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	rec = doJSONRequest(t, env.server, http.MethodDelete, "/api/tasks/alpha?delete_data=1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE 状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	body := restoreWebDecode[deleteTaskBody](t, rec)
	if !body.OK {
		t.Fatalf("响应 = %+v", body)
	}
	if body.DataRemoved {
		t.Errorf("存在 warning 时 data_removed 必须为 false: %+v", body)
	}
	if len(body.Warnings) == 0 {
		t.Errorf("未配置数据目录时应返回 warning: %+v", body)
	}
	if _, err := env.store.GetTask(t.Context(), "alpha"); !errors.Is(err, config.ErrNotFound) {
		t.Errorf("有 warning 时任务行仍应删除，GetTask err = %v", err)
	}
}
