package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"autobackup/internal/backup/incr/index"
	"autobackup/internal/config"
	"autobackup/internal/fsutil"
	"autobackup/internal/restorejob"
	"autobackup/internal/scheduler"
	"autobackup/internal/state"
)

// seededVersion 是测试预置的一个增量版本。
type seededVersion struct {
	id       int64
	volumeID int64
	dlist    string
}

// seedIncrementalVersions 按 count 创建增量版本，时间从旧到新递增，
// 并在备份目录写出同名 dlist 文件。返回顺序为旧 → 新。
func seedIncrementalVersions(t *testing.T, env *restoreWebEnv, taskID string, count int) []seededVersion {
	t.Helper()
	dbPath := filepath.Join(env.dataDir, "index", taskID+".db")
	db, err := index.Open(dbPath)
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()

	versions := make([]seededVersion, 0, count)
	base := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	for i := 0; i < count; i++ {
		name := fmt.Sprintf("%s_v%d.dlist.zip", taskID, i+1)
		volume := &index.RemoteVolume{
			Name:      name,
			Type:      "files",
			Hash:      "hash-" + name,
			State:     "uploaded",
			CreatedAt: base.Format(time.RFC3339),
			Size:      10,
		}
		if err := db.InsertVolume(ctx, volume); err != nil {
			t.Fatalf("写入 dlist 卷 %s 失败: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(env.backupDir, name), []byte("dlist"), 0o644); err != nil {
			t.Fatalf("写 dlist 文件 %s 失败: %v", name, err)
		}
		fileSet := &index.FileSet{
			VolumeID:  volume.ID,
			Timestamp: base.Add(time.Duration(i) * time.Hour).Format(time.RFC3339),
			FileCount: int64(i),
			TotalSize: int64(i * 10),
			IsFull:    i == 0,
			SourceOS:  "windows",
		}
		if err := db.InsertFileSet(ctx, fileSet); err != nil {
			t.Fatalf("写入版本 %d 失败: %v", i, err)
		}
		versions = append(versions, seededVersion{id: fileSet.ID, volumeID: volume.ID, dlist: name})
	}
	return versions
}

func openWebIndexDB(t *testing.T, env *restoreWebEnv, taskID string) *index.DB {
	t.Helper()
	db, err := index.Open(filepath.Join(env.dataDir, "index", taskID+".db"))
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	return db
}

func TestDeleteVersionAPI(t *testing.T) {
	env := restoreWebNewEnv(t)
	task := env.createTask(func(task *config.Task) {
		task.ID = "inc"
		task.Type = config.TaskTypeIncremental
	})
	versions := seedIncrementalVersions(t, env, task.ID, 3)

	// 删除中间版本（非最新）。
	rec := doRequest(env.server, http.MethodPost,
		fmt.Sprintf("/api/tasks/%s/versions/%d/delete", task.ID, versions[1].id))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	body := restoreWebDecode[okBody](t, rec)
	if !body.OK {
		t.Fatalf("响应 = %+v", body)
	}

	db := openWebIndexDB(t, env, task.ID)
	defer func() { _ = db.Close() }()
	ctx := context.Background()

	if _, err := db.GetFileSet(ctx, versions[1].id); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("被删除版本仍存在，err = %v", err)
	}
	if _, err := db.GetVolume(ctx, versions[1].volumeID); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("被删除版本的 dlist 卷记录仍存在，err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(env.backupDir, versions[1].dlist)); !os.IsNotExist(err) {
		t.Fatalf("被删除版本的 dlist 文件仍存在，err = %v", err)
	}
	for _, idx := range []int{0, 2} {
		version := versions[idx]
		if _, err := db.GetFileSet(ctx, version.id); err != nil {
			t.Fatalf("其它版本 %d 应保留: %v", version.id, err)
		}
		if _, err := os.Stat(filepath.Join(env.backupDir, version.dlist)); err != nil {
			t.Fatalf("其它版本 %d 的 dlist 文件不应删除: %v", version.id, err)
		}
	}

	// 版本列表接口应只剩两个版本，最新在前。
	rec = doRequest(env.server, http.MethodGet, "/api/tasks/"+task.ID+"/versions")
	if rec.Code != http.StatusOK {
		t.Fatalf("版本列表状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	list := restoreWebDecode[versionsBody](t, rec)
	if len(list.Versions) != 2 {
		t.Fatalf("删除后版本数 = %d，期望 2: %+v", len(list.Versions), list.Versions)
	}
	if list.Versions[0].ID != versions[2].id || list.Versions[1].ID != versions[0].id {
		t.Fatalf("版本顺序 = %+v，期望 [%d,%d]", list.Versions, versions[2].id, versions[0].id)
	}
}

func TestDeleteVersionAPIConflictsAndErrors(t *testing.T) {
	env := restoreWebNewEnv(t)
	task := env.createTask(func(task *config.Task) {
		task.ID = "inc"
		task.Type = config.TaskTypeIncremental
	})
	versions := seedIncrementalVersions(t, env, task.ID, 2)
	latest := versions[1].id

	// 最新版本 → 409。
	rec := doRequest(env.server, http.MethodPost,
		fmt.Sprintf("/api/tasks/%s/versions/%d/delete", task.ID, latest))
	if rec.Code != http.StatusConflict {
		t.Fatalf("删除最新版本状态码 = %d，期望 409，响应 %s", rec.Code, rec.Body.String())
	}
	errBody := restoreWebDecode[errorBody](t, rec)
	if errBody.OK || errBody.Error == "" {
		t.Fatalf("错误响应 = %+v", errBody)
	}
	db := openWebIndexDB(t, env, task.ID)
	if _, err := db.GetFileSet(context.Background(), latest); err != nil {
		_ = db.Close()
		t.Fatalf("拒绝删除后最新版本应保留: %v", err)
	}
	_ = db.Close()

	// 版本不存在 → 404。
	rec = doRequest(env.server, http.MethodPost,
		fmt.Sprintf("/api/tasks/%s/versions/99999/delete", task.ID))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("删除不存在版本状态码 = %d，期望 404，响应 %s", rec.Code, rec.Body.String())
	}

	// 非法版本 ID → 400。
	for _, vid := range []string{"abc", "0", "-1"} {
		rec = doRequest(env.server, http.MethodPost,
			fmt.Sprintf("/api/tasks/%s/versions/%s/delete", task.ID, vid))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("版本 ID %q 状态码 = %d，期望 400，响应 %s", vid, rec.Code, rec.Body.String())
		}
	}

	// 方法不允许。
	rec = doRequest(env.server, http.MethodGet,
		fmt.Sprintf("/api/tasks/%s/versions/%d/delete", task.ID, versions[0].id))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET 状态码 = %d，期望 405", rec.Code)
	}

	// 非增量任务 → 400。
	full := env.createTask(func(task *config.Task) {
		task.ID = "full"
		task.Type = config.TaskTypeFull
		task.TargetPath = env.backupDir
	})
	rec = doRequest(env.server, http.MethodPost,
		fmt.Sprintf("/api/tasks/%s/versions/1/delete", full.ID))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("全量任务删除版本状态码 = %d，期望 400，响应 %s", rec.Code, rec.Body.String())
	}

	// 索引库不存在 → 404。
	empty := env.createTask(func(task *config.Task) {
		task.ID = "empty"
		task.Type = config.TaskTypeIncremental
	})
	rec = doRequest(env.server, http.MethodPost,
		fmt.Sprintf("/api/tasks/%s/versions/1/delete", empty.ID))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("缺失索引库状态码 = %d，期望 404，响应 %s", rec.Code, rec.Body.String())
	}

	// 路由形状不符合 → 404。
	for _, target := range []string{
		"/api/tasks/" + task.ID + "/files/" + fmt.Sprint(versions[0].id) + "/delete",
		"/api/tasks/" + task.ID + "/versions/" + fmt.Sprint(versions[0].id),
	} {
		rec = doRequest(env.server, http.MethodPost, target)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s 状态码 = %d，期望 404", target, rec.Code)
		}
	}
}

func TestDeleteVersionAPIWithoutManager(t *testing.T) {
	env := restoreWebNewEnv(t)
	task := env.createTask(func(task *config.Task) {
		task.ID = "inc"
		task.Type = config.TaskTypeIncremental
	})
	// 不配置 Restore，删除版本依赖索引库定位，必须返回 503。
	server := New(Options{Bus: state.New(10), Store: env.store, Version: "test-version"})

	rec := doRequest(server, http.MethodPost,
		fmt.Sprintf("/api/tasks/%s/versions/1/delete", task.ID))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("状态码 = %d，期望 503，响应 %s", rec.Code, rec.Body.String())
	}
}

func TestDeleteVersionRejectsWhenTaskLocked(t *testing.T) {
	env := restoreWebNewEnv(t)
	task := env.createTask(func(task *config.Task) {
		task.ID = "inc"
		task.Type = config.TaskTypeIncremental
	})
	versions := seedIncrementalVersions(t, env, task.ID, 2)

	lock, err := fsutil.NewLock(filepath.Join(env.dataDir, "locks", task.ID+".lock"))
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

	rec := doRequest(env.server, http.MethodPost,
		fmt.Sprintf("/api/tasks/%s/versions/%d/delete", task.ID, versions[0].id))
	if rec.Code != http.StatusConflict {
		t.Fatalf("任务锁被占用时状态码 = %d，期望 409，响应 %s", rec.Code, rec.Body.String())
	}

	db := openWebIndexDB(t, env, task.ID)
	defer func() { _ = db.Close() }()
	if _, err := db.GetFileSet(context.Background(), versions[0].id); err != nil {
		t.Fatalf("拒绝删除后版本应保留: %v", err)
	}
}

func TestDeleteVersionRejectsActiveRestoreJob(t *testing.T) {
	env := restoreWebNewEnv(t)
	task := env.createTask(func(task *config.Task) {
		task.ID = "inc"
		task.Type = config.TaskTypeIncremental
	})
	versions := seedIncrementalVersions(t, env, task.ID, 2)

	if _, _, err := env.manager.Submit(restorejob.SubmitRequest{
		TaskID:    task.ID,
		TargetDir: filepath.Join(env.root, "restore"),
	}); err != nil {
		t.Fatalf("提交恢复作业失败: %v", err)
	}

	rec := doRequest(env.server, http.MethodPost,
		fmt.Sprintf("/api/tasks/%s/versions/%d/delete", task.ID, versions[0].id))
	if rec.Code != http.StatusConflict {
		t.Fatalf("存在排队恢复作业时状态码 = %d，期望 409，响应 %s", rec.Code, rec.Body.String())
	}

	db := openWebIndexDB(t, env, task.ID)
	defer func() { _ = db.Close() }()
	if _, err := db.GetFileSet(context.Background(), versions[0].id); err != nil {
		t.Fatalf("拒绝删除后版本应保留: %v", err)
	}
}

func TestDeleteVersionRejectsRunningOrQueuedBackup(t *testing.T) {
	env := restoreWebNewEnv(t)
	task := env.createTask(func(task *config.Task) {
		task.ID = "inc"
		task.Type = config.TaskTypeIncremental
	})
	versions := seedIncrementalVersions(t, env, task.ID, 2)

	runner := &blockingRunner{started: make(chan string, 1), release: make(chan struct{})}
	sched := scheduler.New(scheduler.Options{
		Store:  env.store,
		Runner: runner,
		Tick:   10 * time.Millisecond,
		Reload: 10 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	if err := sched.Start(ctx); err != nil {
		cancel()
		t.Fatalf("启动调度器失败: %v", err)
	}
	t.Cleanup(func() {
		close(runner.release)
		cancel()
		sched.Wait()
	})
	env.server.sched = sched

	if !sched.Enqueue(task.ID) {
		t.Fatal("任务入队失败")
	}
	rec := doRequest(env.server, http.MethodPost,
		fmt.Sprintf("/api/tasks/%s/versions/%d/delete", task.ID, versions[0].id))
	if rec.Code != http.StatusConflict {
		t.Fatalf("任务运行或排队时状态码 = %d，期望 409，响应 %s", rec.Code, rec.Body.String())
	}
}
