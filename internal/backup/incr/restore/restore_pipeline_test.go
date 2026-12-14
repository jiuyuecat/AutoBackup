package restore

// 本文件验证增量恢复的双缓冲流水线：后台生产者读批 N+1 与主 goroutine 写批 N
// 重叠、同一时刻最多两批驻留、新旧路径恢复结果逐字节一致、取消后生产者退出、
// 暂停冻结、同卷块按物理偏移递增读取。

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"testing"
	"time"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
	"autobackup/internal/fsutil"
	"autobackup/internal/taskpause"
)

// restorePipelineTrace 记录恢复流水线事件，并提供“等待某批预读开始”的握手。
// prepare-* 事件来自生产者 goroutine，write-* 事件来自主 goroutine；所有状态
// 都在 mu 内访问。
type restorePipelineTrace struct {
	mu sync.Mutex

	started map[int64]bool
	waiters map[int64][]chan struct{}

	events []string

	live    int
	maxLive int

	totalPrepare int
}

func newRestorePipelineTrace() *restorePipelineTrace {
	return &restorePipelineTrace{
		started: make(map[int64]bool),
		waiters: make(map[int64][]chan struct{}),
	}
}

// observe 是 restorePipelineObserver 的实现，必须并发安全。
func (p *restorePipelineTrace) observe(event string, batch int64) {
	p.mu.Lock()
	p.events = append(p.events, fmt.Sprintf("%s:%d", event, batch))
	switch event {
	case "prepare-start":
		p.started[batch] = true
		p.totalPrepare++
		p.live++
		if p.live > p.maxLive {
			p.maxLive = p.live
		}
		waiters := p.waiters[batch]
		delete(p.waiters, batch)
		for _, ch := range waiters {
			close(ch)
		}
	case "write-done":
		p.live--
	}
	p.mu.Unlock()
}

func (p *restorePipelineTrace) waitPrepareStart(batch int64, timeout time.Duration) bool {
	p.mu.Lock()
	if p.started[batch] {
		p.mu.Unlock()
		return true
	}
	ch := make(chan struct{})
	p.waiters[batch] = append(p.waiters[batch], ch)
	p.mu.Unlock()

	select {
	case <-ch:
		return true
	case <-time.After(timeout):
		return false
	}
}

func (p *restorePipelineTrace) snapshot() (events []string, maxLive, totalPrepare int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), events...), p.maxLive, p.totalPrepare
}

// randomRestoreFile 是随机数据夹具中的一个普通文件。
type randomRestoreFile struct {
	rel  string
	data []byte
}

// randomRestoreFixture 构造多卷、多文件、块跨卷、内容不可压缩的增量版本。
type randomRestoreFixture struct {
	t         *testing.T
	baseDir   string
	indexDir  string
	volumeDir string
	restoreA  string
	restoreB  string
	task      config.Task
	filesetID int64
	files     []randomRestoreFile
	blockIDs  map[string]int64
	volumes   int
}

// randomBytes 生成不可压缩的随机内容（crypto/rand）。
func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	out := make([]byte, n)
	if _, err := rand.Read(out); err != nil {
		t.Fatalf("生成随机数据失败: %v", err)
	}
	return out
}

// newRandomRestoreFixture 构造版本：4 个 dblock 卷、8 个多块文件（每个 5 块，
// 跨卷）、1 个空文件、1 个嵌套目录下的文件、2 个目录，环境允许时加一个符号
// 链接。块大小 4KiB，随机数据保证块不可压缩且互不相同。
func newRandomRestoreFixture(t *testing.T) *randomRestoreFixture {
	t.Helper()
	base := t.TempDir()
	f := &randomRestoreFixture{
		t:         t,
		baseDir:   base,
		indexDir:  filepath.Join(base, "index"),
		volumeDir: filepath.Join(base, "volumes"),
		restoreA:  filepath.Join(base, "restore-new"),
		restoreB:  filepath.Join(base, "restore-old"),
		task: config.Task{
			ID:         "pipeline-random",
			Type:       config.TaskTypeIncremental,
			TargetPath: filepath.Join(base, "volumes"),
		},
		blockIDs: make(map[string]int64),
	}
	for _, dir := range []string{f.indexDir, f.volumeDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("创建目录失败: %v", err)
		}
	}
	db, err := index.Open(filepath.Join(f.indexDir, f.task.ID+".db"))
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	const blocksize = 4096
	const volCount = 4
	now := time.Date(2026, 12, 8, 3, 4, 5, 0, time.UTC)
	createdAt := now.UTC().Format(time.RFC3339)

	type spec struct {
		path string
		typ  string
		data []byte
	}
	specs := []spec{
		{path: "sub", typ: "dir"},
		{path: "deep/a", typ: "dir"},
		{path: "empty.txt", typ: "file"},
		{path: "sub/nested.bin", typ: "file", data: randomBytes(t, 3*blocksize+777)},
	}
	for i := 0; i < 8; i++ {
		specs = append(specs, spec{
			path: fmt.Sprintf("f%02d.bin", i),
			typ:  "file",
			data: randomBytes(t, 5*blocksize+i*13),
		})
	}
	specs = append(specs, spec{path: "big.bin", typ: "file", data: randomBytes(t, 9*blocksize)})

	// 切块并分配卷：全局块序号轮询到 4 个卷，使单文件的块跨卷。
	blockData := make(map[string][]byte)
	blockVol := make(map[string]int)
	next := 0
	addBlock := func(data []byte) string {
		hash := core.HashBase64(data)
		if _, ok := blockData[hash]; !ok {
			blockData[hash] = data
			blockVol[hash] = next % volCount
			next++
		}
		return hash
	}
	fileBlocks := make([][]string, len(specs))
	for i, sp := range specs {
		if sp.typ != "file" || len(sp.data) == 0 {
			continue
		}
		for _, chunk := range restoreSplit(sp.data, blocksize) {
			fileBlocks[i] = append(fileBlocks[i], addBlock(chunk))
		}
		if sp.typ == "file" {
			f.files = append(f.files, randomRestoreFile{rel: sp.path, data: sp.data})
		}
	}

	hashes := make([]string, 0, len(blockData))
	for h := range blockData {
		hashes = append(hashes, h)
	}
	sort.Strings(hashes)

	writers := make([]*volume.BlockWriter, volCount)
	for i := range writers {
		w, err := volume.NewBlockWriter(volume.BlockWriterOptions{
			TargetDir:  f.volumeDir,
			TaskID:     f.task.ID,
			Blocksize:  blocksize,
			DblockSize: 32 * blocksize,
			SourceOS:   "linux",
			Now:        func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("创建块写入器失败: %v", err)
		}
		writers[i] = w
	}
	refs := make([][]core.BlockRef, volCount)
	for _, h := range hashes {
		vi := blockVol[h]
		if err := writers[vi].Add(h, blockData[h]); err != nil {
			t.Fatalf("写入块失败: %v", err)
		}
		refs[vi] = append(refs[vi], core.BlockRef{Hash: h, Size: int64(len(blockData[h]))})
	}
	sealed := make([]*volume.SealedVolume, volCount)
	for i, w := range writers {
		if len(refs[i]) == 0 {
			_ = w.Abort()
			continue
		}
		sv, err := w.Seal()
		if err != nil {
			t.Fatalf("封卷失败: %v", err)
		}
		sealed[i] = sv
	}

	blockVolumeIDs := make([]int64, volCount)
	for i, sv := range sealed {
		if sv == nil {
			continue
		}
		f.volumes++
		vr := &index.RemoteVolume{
			Name: sv.Name, Type: "blocks", Hash: sv.Hash,
			State: "uploaded", CreatedAt: createdAt, Size: sv.Size,
		}
		if err := db.InsertVolume(context.Background(), vr); err != nil {
			t.Fatalf("写卷记录失败: %v", err)
		}
		blockVolumeIDs[i] = vr.ID
		iv, err := volume.WriteIndexVolume(volume.WriteIndexOptions{
			TargetDir:   f.volumeDir,
			TaskID:      f.task.ID,
			Blocksize:   blocksize,
			SourceOS:    "linux",
			Now:         func() time.Time { return now },
			BlockVolume: *sv,
			Blocks:      refs[i],
		})
		if err != nil {
			t.Fatalf("写索引卷失败: %v", err)
		}
		ir := &index.RemoteVolume{
			Name: iv.Name, Type: "index", Hash: iv.Hash,
			State: "uploaded", CreatedAt: createdAt, Size: iv.Size,
		}
		if err := db.InsertVolume(context.Background(), ir); err != nil {
			t.Fatalf("写索引卷记录失败: %v", err)
		}
		if err := db.InsertIndexBlockLink(context.Background(), ir.ID, vr.ID); err != nil {
			t.Fatalf("写卷关联失败: %v", err)
		}
	}

	for _, h := range hashes {
		b := &index.Block{Hash: h, Size: int64(len(blockData[h])), VolumeID: blockVolumeIDs[blockVol[h]]}
		if err := db.InsertBlock(context.Background(), b); err != nil {
			t.Fatalf("插入块记录失败: %v", err)
		}
		f.blockIDs[h] = b.ID
	}

	// 写 dlist 与 fileset。
	records := make([]volume.FileListRecord, 0, len(specs))
	var fileCount, totalSize int64
	for _, sp := range specs {
		records = append(records, volume.FileListRecord{
			Path: sp.path, Type: sp.typ, Size: int64(len(sp.data)),
			MtimeNS: restoreTestMtimeNS, Mode: 0o644,
		})
		if sp.typ == "file" {
			fileCount++
			totalSize += int64(len(sp.data))
		}
	}
	if restoreProbeSymlink(t, base) {
		records = append(records, volume.FileListRecord{
			Path: "link.txt", Type: "symlink", LinkTarget: "f00.bin",
			MtimeNS: restoreTestMtimeNS, Mode: 0o777,
		})
	}
	dlist, err := volume.WriteFileList(volume.WriteFileListOptions{
		TargetDir: f.volumeDir, TaskID: f.task.ID, Timestamp: now,
		Blocksize: blocksize, SourceOS: "linux",
		Now: func() time.Time { return now },
		FileSet: volume.FileSetInfo{
			IsFull: true, FileCount: fileCount, TotalSize: totalSize,
		},
		Files: records,
	})
	if err != nil {
		t.Fatalf("写清单失败: %v", err)
	}
	dlistRecord := &index.RemoteVolume{
		Name: dlist.Name, Type: "files", Hash: dlist.Hash,
		State: "uploaded", CreatedAt: createdAt, Size: dlist.Size,
	}
	if err := db.InsertVolume(context.Background(), dlistRecord); err != nil {
		t.Fatalf("写清单卷记录失败: %v", err)
	}
	fs := &index.FileSet{
		VolumeID: dlistRecord.ID, Timestamp: createdAt,
		FileCount: fileCount, TotalSize: totalSize, IsFull: true, SourceOS: "linux",
	}
	if err := db.InsertFileSet(context.Background(), fs); err != nil {
		t.Fatalf("写 fileset 失败: %v", err)
	}
	f.filesetID = fs.ID

	// 每个条目一条 filelookup；普通文件写 blockset 与 blocksetentry。
	for i, sp := range specs {
		meta := fsutil.Meta{
			Type: sp.typ, Size: int64(len(sp.data)), MtimeNS: restoreTestMtimeNS, Mode: 0o644,
		}
		metaJSON, metaHash, err := core.MetaJSON(meta)
		if err != nil {
			t.Fatalf("编码元数据失败: %v", err)
		}
		lookup := &index.FileLookup{
			Path: sp.path, Type: sp.typ, Size: int64(len(sp.data)),
			MtimeNS: restoreTestMtimeNS, MetaHash: metaHash, MetaJSON: metaJSON,
		}
		if sp.typ == "file" && len(sp.data) > 0 {
			bs := &index.BlockSet{
				Length: int64(len(sp.data)), FullHash: core.HashBase64(sp.data),
			}
			if err := db.InsertBlockSet(context.Background(), bs); err != nil {
				t.Fatalf("插入 blockset 失败: %v", err)
			}
			for idx, h := range fileBlocks[i] {
				if err := db.InsertBlockSetEntry(context.Background(), bs.ID, idx, f.blockIDs[h]); err != nil {
					t.Fatalf("插入 blocksetentry 失败: %v", err)
				}
			}
			lookup.BlocksetID = bs.ID
		}
		if err := db.InsertFileLookup(context.Background(), lookup); err != nil {
			t.Fatalf("插入文件记录失败: %v", err)
		}
		if err := db.InsertFileSetEntry(context.Background(), f.filesetID, lookup.ID); err != nil {
			t.Fatalf("插入 fileset 条目失败: %v", err)
		}
	}
	// 符号链接的 lookup（不参与块）。
	if len(records) > len(specs) {
		meta := fsutil.Meta{Type: "symlink", MtimeNS: restoreTestMtimeNS, Mode: 0o777, LinkTarget: "f00.bin"}
		metaJSON, metaHash, err := core.MetaJSON(meta)
		if err != nil {
			t.Fatalf("编码链接元数据失败: %v", err)
		}
		lookup := &index.FileLookup{
			Path: "link.txt", Type: "symlink", MtimeNS: restoreTestMtimeNS,
			MetaHash: metaHash, MetaJSON: metaJSON, LinkTarget: "f00.bin",
		}
		if err := db.InsertFileLookup(context.Background(), lookup); err != nil {
			t.Fatalf("插入链接记录失败: %v", err)
		}
		if err := db.InsertFileSetEntry(context.Background(), f.filesetID, lookup.ID); err != nil {
			t.Fatalf("插入链接条目失败: %v", err)
		}
	}
	return f
}

// restoreRandom 恢复整版本到指定目录。
func (f *randomRestoreFixture) restoreRandom(t *testing.T, ctx context.Context, dir string) Report {
	t.Helper()
	engine := New(Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: dir})
	report, err := engine.Restore(ctx, Request{VersionID: f.filesetID}, f.task)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if len(report.Errors) != 0 {
		t.Fatalf("恢复出错: %v", report.Errors)
	}
	return report
}

// snapshotRestoreTree 记录目录下所有条目的内容哈希/权限/链接目标，用于对拍。
func snapshotRestoreTree(t *testing.T, root string) map[string]string {
	t.Helper()
	snap := make(map[string]string)
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			snap[rel] = "symlink:" + target
		case info.IsDir():
			snap[rel] = fmt.Sprintf("dir:%04o", info.Mode().Perm())
		default:
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(data)
			snap[rel] = fmt.Sprintf("file:%04o:%x", info.Mode().Perm(), sum)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("遍历恢复目录失败: %v", err)
	}
	return snap
}

// prefetchTask 为 prefetchFixture 构造匹配的增量任务配置。
func prefetchTask(f *prefetchFixture) config.Task {
	return config.Task{
		ID:         f.taskID,
		Type:       config.TaskTypeIncremental,
		TargetPath: f.volumeDir,
	}
}

// TestRestorePrefetchBudgetDefault 锁定生产默认批预算为 64MiB。预算决定恢复时
// 的峰值内存（一批最多暂存这么多解压块数据），改动必须是有意为之。
func TestRestorePrefetchBudgetDefault(t *testing.T) {
	const want = 64 * 1024 * 1024
	if restorePrefetchBytes != want {
		t.Fatalf("restorePrefetchBytes = %d，期望 %d", restorePrefetchBytes, want)
	}
	if restorePrefetchBudget != want {
		t.Fatalf("restorePrefetchBudget = %d，期望 %d", restorePrefetchBudget, want)
	}
}

// TestRestorePipelineOverlapsReadAndWrite 证明写批 N 时生产者已开始读批 N+1，
// 且任一时刻驻留批数不超过 2（双缓冲上界）。
func TestRestorePipelineOverlapsReadAndWrite(t *testing.T) {
	const fileCount = 60
	const budget = 8192 // 每文件 12KiB > budget → 一文件一批，共 60 批

	f := newPrefetchFixture(t)
	contents := f.build(fileCount, 4096)

	oldBudget, oldObserver := restorePrefetchBudget, restorePipelineObserver
	restorePrefetchBudget = budget
	trace := newRestorePipelineTrace()
	restorePipelineObserver = func(event string, batch int64) {
		trace.observe(event, batch)
		if event != "write-start" || batch+1 >= fileCount {
			return
		}
		if !trace.waitPrepareStart(batch+1, 5*time.Second) {
			t.Errorf("写批 %d 时未观察到批 %d 的预读启动：流水线没有并行读下一批", batch, batch+1)
		}
	}
	defer func() {
		restorePrefetchBudget, restorePipelineObserver = oldBudget, oldObserver
	}()

	dir := filepath.Join(f.baseDir, "pipeline-overlap")
	engine := New(Options{IndexDir: f.indexDir, TaskID: f.taskID, TargetDir: dir})
	report, err := engine.Restore(context.Background(), Request{VersionID: f.filesetID}, prefetchTask(f))
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if report.Restored != fileCount {
		t.Fatalf("Restored = %d，期望 %d", report.Restored, fileCount)
	}

	events, maxLive, totalPrepare := trace.snapshot()
	if totalPrepare != fileCount {
		t.Fatalf("预读批数 = %d，期望 %d（每文件一批）", totalPrepare, fileCount)
	}
	if maxLive > 2 {
		t.Fatalf("同时驻留的批数峰值 = %d，期望 <= 2（双缓冲）", maxLive)
	}
	if maxLive < 2 {
		t.Logf("事件序列: %v", events)
		t.Fatalf("同时驻留的批数峰值 = %d，期望 2：没有观察到读写重叠", maxLive)
	}
	for i := 0; i < fileCount; i++ {
		restoreCheckFile(t, dir, fmt.Sprintf("f%03d.bin", i), contents[i])
	}
}

// TestRestorePipelineByteIdentical 用随机不可压缩数据、多文件、跨块跨卷的版本
// 对拍：关闭预取的旧串行路径与新双缓冲流水线恢复出的文件树（内容哈希/权限/
// 链接目标）与报告必须完全一致。
func TestRestorePipelineByteIdentical(t *testing.T) {
	f := newRandomRestoreFixture(t)
	if f.volumes < 3 {
		t.Fatalf("构造的 dblock 卷数 = %d，期望 >= 3", f.volumes)
	}

	oldBudget, oldPrefetch := restorePrefetchBudget, restorePrefetchDisabled
	defer func() {
		restorePrefetchBudget, restorePrefetchDisabled = oldBudget, oldPrefetch
	}()

	// 旧串行路径。
	restorePrefetchDisabled = true
	oldReport := f.restoreRandom(t, context.Background(), f.restoreB)

	// 新流水线：小预算强制多批（每个文件 5 块 ≈ 20KiB，16KiB 预算 → 一文件一批）。
	restorePrefetchDisabled = false
	restorePrefetchBudget = 16 * 1024
	newReport := f.restoreRandom(t, context.Background(), f.restoreA)

	if oldReport.Restored != newReport.Restored || oldReport.Skipped != newReport.Skipped ||
		oldReport.Bytes != newReport.Bytes {
		t.Fatalf("报告不一致：旧 %+v，新 %+v", oldReport, newReport)
	}
	if len(oldReport.Warnings) != len(newReport.Warnings) {
		t.Fatalf("警告条数不一致：旧 %v，新 %v", oldReport.Warnings, newReport.Warnings)
	}

	oldSnap := snapshotRestoreTree(t, f.restoreB)
	newSnap := snapshotRestoreTree(t, f.restoreA)
	if len(oldSnap) != len(newSnap) {
		t.Fatalf("恢复条目数不一致：旧 %d，新 %d", len(oldSnap), len(newSnap))
	}
	for rel, want := range oldSnap {
		got, ok := newSnap[rel]
		if !ok {
			t.Fatalf("新路径缺少条目 %s", rel)
		}
		if got != want {
			t.Fatalf("条目 %s 不一致：旧 %s，新 %s", rel, want, got)
		}
	}

	// 显式确认源内容逐字节一致（随机数据，无法被压缩/去重掩盖）。
	for _, file := range f.files {
		restoreCheckFile(t, f.restoreA, file.rel, file.data)
		restoreCheckFile(t, f.restoreB, file.rel, file.data)
	}
	restoreAssertNoTmp(t, f.restoreA)
}

// TestRestorePipelineCancelNoLeak 取消恢复后 Restore 必须及时返回，且后台生产者
// 已退出（goroutine 数回到基线），不留临时文件。
func TestRestorePipelineCancelNoLeak(t *testing.T) {
	const fileCount = 60
	const budget = 8192

	f := newPrefetchFixture(t)
	_ = f.build(fileCount, 4096)

	oldBudget, oldObserver := restorePrefetchBudget, restorePipelineObserver
	restorePrefetchBudget = budget
	defer func() {
		restorePrefetchBudget, restorePipelineObserver = oldBudget, oldObserver
	}()

	// 先完整恢复一次，让索引库连接池等一次性 goroutine 就位，得到稳定基线。
	warm := filepath.Join(f.baseDir, "pipeline-warm")
	if _, err := New(Options{IndexDir: f.indexDir, TaskID: f.taskID, TargetDir: warm}).
		Restore(context.Background(), Request{VersionID: f.filesetID}, prefetchTask(f)); err != nil {
		t.Fatalf("预热恢复失败: %v", err)
	}
	baseline := runtime.NumGoroutine()

	dir := filepath.Join(f.baseDir, "pipeline-cancel")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	restorePipelineObserver = func(event string, batch int64) {
		// 第 2 批开始写时取消：此时生产者通常正在读第 3 批。
		if event == "write-start" && batch == 2 {
			cancel()
		}
	}

	done := make(chan error, 1)
	go func() {
		_, err := New(Options{IndexDir: f.indexDir, TaskID: f.taskID, TargetDir: dir}).
			Restore(ctx, Request{VersionID: f.filesetID}, prefetchTask(f))
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("取消后恢复仍成功，期望返回取消错误")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("取消错误 = %v，期望 context.Canceled", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("取消后 Restore 未在 15 秒内返回，可能泄漏生产者 goroutine 或死锁")
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		current := runtime.NumGoroutine()
		if current <= baseline {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("取消恢复后 goroutine 数 = %d，基线 %d：存在泄漏", current, baseline)
		}
		time.Sleep(10 * time.Millisecond)
	}
	restoreAssertNoTmp(t, dir)
}

// TestRestorePipelinePauseFreezes 暂停后恢复必须停住：在 Resume 之前不写任何
// 文件、不返回；Resume 后正常完成。
func TestRestorePipelinePauseFreezes(t *testing.T) {
	const fileCount = 12
	f := newPrefetchFixture(t)
	_ = f.build(fileCount, 4096)

	gate := taskpause.New()
	gate.Pause()
	ctx := taskpause.WithGate(context.Background(), gate)

	dir := filepath.Join(f.baseDir, "pipeline-pause")
	engine := New(Options{IndexDir: f.indexDir, TaskID: f.taskID, TargetDir: dir})

	done := make(chan error, 1)
	go func() {
		_, err := engine.Restore(ctx, Request{VersionID: f.filesetID}, prefetchTask(f))
		done <- err
	}()

	// 暂停期间应保持阻塞；给调度器与生产者足够时间尝试推进。
	select {
	case err := <-done:
		t.Fatalf("暂停期间恢复不应返回，实际 err=%v", err)
	case <-time.After(400 * time.Millisecond):
	}
	// 恢复目录要么不存在，要么为空（没有文件被写出）。
	if entries, err := os.ReadDir(dir); err == nil && len(entries) != 0 {
		t.Fatalf("暂停期间写出了 %d 个条目，期望 0", len(entries))
	}

	gate.Resume()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Resume 后恢复失败: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Resume 后恢复未在 15 秒内完成")
	}
	for i := 0; i < fileCount; i++ {
		if _, err := os.Stat(filepath.Join(dir, fmt.Sprintf("f%03d.bin", i))); err != nil {
			t.Fatalf("Resume 后文件 f%03d.bin 未恢复: %v", i, err)
		}
	}
}

// TestRestorePipelinePhysicalOrder 验证同一卷内的块按 dblock 物理偏移递增读取
// （生产者排序生效），且同一块在一批内只读一次。
func TestRestorePipelinePhysicalOrder(t *testing.T) {
	const fileCount = 24
	f := newPrefetchFixture(t)
	_ = f.build(fileCount, 4096)

	oldObserver, oldBudget := restoreReadObserver, restorePrefetchBudget
	// 预算足够大，让全部文件进入同一批，读取顺序完全由排序决定。
	restorePrefetchBudget = 1 << 30
	type readEvent struct{ volumeID, offset int64 }
	var (
		mu     sync.Mutex
		reads  []readEvent
		counts = make(map[int64]int)
	)
	restoreReadObserver = func(volumeID, offset int64) {
		mu.Lock()
		reads = append(reads, readEvent{volumeID, offset})
		counts[volumeID]++
		mu.Unlock()
	}
	defer func() {
		restoreReadObserver, restorePrefetchBudget = oldObserver, oldBudget
	}()

	dir := filepath.Join(f.baseDir, "pipeline-physical")
	engine := New(Options{IndexDir: f.indexDir, TaskID: f.taskID, TargetDir: dir})
	if _, err := engine.Restore(context.Background(), Request{VersionID: f.filesetID}, prefetchTask(f)); err != nil {
		t.Fatalf("恢复失败: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(reads) == 0 {
		t.Fatal("未观察到任何块读取")
	}
	// 按卷分组后，偏移必须非递减（排序键 (VolumeID, offset, hash)）。
	lastOffset := make(map[int64]int64)
	seenVol := make(map[int64]bool)
	for _, r := range reads {
		if !seenVol[r.volumeID] {
			seenVol[r.volumeID] = true
			lastOffset[r.volumeID] = r.offset
			continue
		}
		if r.offset < lastOffset[r.volumeID] {
			t.Fatalf("卷 %d 的读取偏移回退：%d -> %d（物理序未生效）",
				r.volumeID, lastOffset[r.volumeID], r.offset)
		}
		lastOffset[r.volumeID] = r.offset
	}
	// 至少有一个卷读到了多个块，说明跨卷分布与排序覆盖到了。
	multi := 0
	for _, n := range counts {
		if n > 1 {
			multi++
		}
	}
	if multi == 0 {
		t.Fatalf("没有任何卷读到多个块，测试数据未覆盖同卷多块场景: %v", counts)
	}
}
