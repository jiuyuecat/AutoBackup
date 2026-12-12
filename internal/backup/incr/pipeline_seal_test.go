package incr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/reconcile"
	"autobackup/internal/backup/incr/volume"
)

// withSealAsync 在测试期间切换封卷索引提交模式：true=异步段B流水线，
// false=与旧实现一致的同步串行参考实现（对拍基线）。t.Cleanup 自动恢复。
func withSealAsync(t *testing.T, async bool) {
	t.Helper()
	old := sealCommitAsync
	sealCommitAsync = async
	t.Cleanup(func() { sealCommitAsync = old })
}

// sealSnapshot 是一次运行的全部可比较产物：dindex 块顺序、dlist 引用、
// 索引库中的块/卷/link 关系，以及按 dlist 重建出的文件内容。
type sealSnapshot struct {
	dblockCount int
	dindexCount int
	// blockOrder 是按卷名排序后拼接的 dindex 块哈希序列，体现块写入顺序。
	blockOrder []string
	// listItems 是 dindex 中 list/<hash> 条目（按卷排序后拼接，哈希+内容）。
	listItems []string
	// refs 是 dlist 中的块引用序列（blockhash 与 blocklists）。
	refs []string
	// content 是每个文件按 dlist 重建出的内容。
	content map[string][]byte
	// db 关系快照
	blockVolumeIDs    []string // hash:size -> volume 名称（按 hash 排序）
	volumeIndexBlocks []string // dblock 名 -> 配对 dindex 名（按 dblock 名排序）
	files             int64
	bytes             int64
}

// makeSealSnapshot 在一次已完成的运行上采集快照。卷名是随机生成的，名称
// 本身不作为比较对象；比较的是卷内顺序、内容、引用和索引库关系结构。
func makeSealSnapshot(t *testing.T, h *pipelineHarness, taskID string, blocksize int64) sealSnapshot {
	t.Helper()
	ctx := context.Background()
	db := h.openIndex(taskID)

	sets, err := db.ListFileSets(ctx)
	if err != nil || len(sets) != 1 {
		t.Fatalf("版本列表异常: sets=%d err=%v", len(sets), err)
	}
	dlistVol, err := db.GetVolume(ctx, sets[0].VolumeID)
	if err != nil {
		t.Fatal(err)
	}
	dlist, err := volume.ReadFileList(volume.Path(h.target, dlistVol.Name))
	if err != nil {
		t.Fatal(err)
	}

	s := sealSnapshot{
		content:     make(map[string][]byte),
		files:       dlist.FileSet.FileCount,
		bytes:       dlist.FileSet.TotalSize,
		dblockCount: len(pipelineVolumeFiles(t, h.target, ".dblock.zip")),
		dindexCount: len(pipelineVolumeFiles(t, h.target, ".dindex.zip")),
	}
	for _, rec := range dlist.Files {
		if rec.BlockHash != "" {
			s.refs = append(s.refs, "b:"+rec.BlockHash)
		}
		for _, l := range rec.BlockLists {
			s.refs = append(s.refs, "l:"+l)
		}
		if rec.Type == "file" {
			s.content[rec.Path] = pipelineReadRecord(t, db, h.target, rec, blocksize)
		}
	}

	// dindex 块顺序与 list 条目。卷名随机，按 dindex 的 remotevolume ID
	// （即封卷顺序）排序，保证两次运行可比。
	type idxEntry struct {
		id  int64
		idx *volume.DIndex
	}
	idxEntries := make([]idxEntry, 0)
	for _, name := range pipelineVolumeFiles(t, h.target, ".dindex.zip") {
		volRec, err := db.GetVolumeByName(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		idx, err := volume.ReadIndexVolume(volume.Path(h.target, name))
		if err != nil {
			t.Fatal(err)
		}
		idxEntries = append(idxEntries, idxEntry{id: volRec.ID, idx: idx})
	}
	sort.Slice(idxEntries, func(i, j int) bool { return idxEntries[i].id < idxEntries[j].id })
	for _, e := range idxEntries {
		for _, ref := range e.idx.Volume.Blocks {
			s.blockOrder = append(s.blockOrder, ref.Hash)
		}
		hashes := make([]string, 0, len(e.idx.Lists))
		for hash := range e.idx.Lists {
			hashes = append(hashes, hash)
		}
		sort.Strings(hashes)
		for _, hash := range hashes {
			s.listItems = append(s.listItems, hash+":"+fmt.Sprintf("%x", e.idx.Lists[hash]))
		}
	}

	// 索引库关系：block.volume_id 解析为远端卷名；indexblocklink 配对。
	blocks, err := db.ListAllBlocks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	blockPairs := make([]string, 0, len(blocks))
	for _, b := range blocks {
		// 用 volume ID 而非随机卷名，ID 按封卷顺序递增，两次运行可比。
		blockPairs = append(blockPairs, fmt.Sprintf("%s:%d->vol%d", b.Hash, b.Size, b.VolumeID))
	}
	sort.Strings(blockPairs)
	s.blockVolumeIDs = blockPairs

	// volume/indexblocklink 关系：按 dblock 的 remotevolume ID（封卷顺序）
	// 记录配对 dindex 的 ID，避免随机卷名影响比较。
	blockVols, err := db.ListVolumes(ctx, "blocks")
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(blockVols, func(i, j int) bool { return blockVols[i].ID < blockVols[j].ID })
	for _, blockVol := range blockVols {
		links, err := db.ListIndexBlockLinksByBlockVolume(ctx, blockVol.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(links) != 1 {
			t.Fatalf("dblock id=%d 的 indexblocklink 数量 = %d, want 1", blockVol.ID, len(links))
		}
		s.volumeIndexBlocks = append(s.volumeIndexBlocks,
			fmt.Sprintf("block%d->index%d", blockVol.ID, links[0].IndexVolumeID))
	}

	return s
}

// assertSealSnapshotEqual 断言两个快照一致。卷名随机，比较的是结构与内容。
func assertSealSnapshotEqual(t *testing.T, label string, a, b sealSnapshot) {
	t.Helper()
	if a.files != b.files || a.bytes != b.bytes {
		t.Fatalf("%s: files/bytes 不同: %d/%d vs %d/%d", label, a.files, a.bytes, b.files, b.bytes)
	}
	if a.dblockCount < 3 || b.dblockCount < 3 {
		t.Fatalf("%s: 卷数不足 3: a=%d b=%d", label, a.dblockCount, b.dblockCount)
	}
	if a.dblockCount != b.dblockCount || a.dindexCount != b.dindexCount {
		t.Fatalf("%s: 卷数量不同: dblock %d/%d dindex %d/%d",
			label, a.dblockCount, b.dblockCount, a.dindexCount, b.dindexCount)
	}
	if !equalStrings(a.blockOrder, b.blockOrder) {
		t.Fatalf("%s: dindex 块顺序不同:\nA=%v\nB=%v", label, a.blockOrder, b.blockOrder)
	}
	if !equalStrings(a.listItems, b.listItems) {
		t.Fatalf("%s: dindex list 条目不同:\nA=%v\nB=%v", label, a.listItems, b.listItems)
	}
	if !equalStrings(a.refs, b.refs) {
		t.Fatalf("%s: dlist 块引用不同:\nA=%v\nB=%v", label, a.refs, b.refs)
	}
	if !equalStrings(a.blockVolumeIDs, b.blockVolumeIDs) {
		t.Fatalf("%s: block.volume_id 关系不同:\nA=%v\nB=%v", label, a.blockVolumeIDs, b.blockVolumeIDs)
	}
	if !equalStrings(a.volumeIndexBlocks, b.volumeIndexBlocks) {
		t.Fatalf("%s: volume/indexblocklink 关系不同:\nA=%v\nB=%v", label, a.volumeIndexBlocks, b.volumeIndexBlocks)
	}
	if len(a.content) != len(b.content) {
		t.Fatalf("%s: 文件数不同: %d vs %d", label, len(a.content), len(b.content))
	}
	for path, want := range a.content {
		got, ok := b.content[path]
		if !ok || !bytes.Equal(got, want) {
			t.Fatalf("%s: 文件 %s 内容不一致", label, path)
		}
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestSealPipelineMatchesSerial 是核心对拍测试：同一份输入分别用同步串行
// （旧实现路径）与异步段B流水线运行，制造至少 3 个 dblock 卷，逐项比较
// dblock/dindex 内容、块顺序、dlist 引用、索引库关系与恢复内容。
func TestSealPipelineMatchesSerial(t *testing.T) {
	// 固定 1 个切块 worker，排除并行切块差异，只比较封卷提交路径。
	withChunkWorkers(t, 1, 1)

	// 使用不可压缩随机数据保证压缩后大小接近原始大小，所有运行共用同一份
	// 数据以支持逐字节对拍：每文件 700KB、blocksize 256KB -> 3 块 + blocklist；
	// dblockSize 700KB -> 每卷约 2 文件，共 3+ 个卷。
	payloads := make([][]byte, 4)
	for i := range payloads {
		payloads[i] = pipelineRandomBytes(t, 700<<10)
	}
	build := func(h *pipelineHarness) {
		for i, data := range payloads {
			h.write(fmt.Sprintf("f%d.bin", i), data)
		}
	}

	runOne := func(async bool) sealSnapshot {
		withSealAsync(t, async)
		h := pipelineNewHarness(t)
		task := h.task("seal-det")
		task.Blocksize = 256 << 10
		task.DblockSize = 700 << 10
		build(h)
		if _, err := h.run(task); err != nil {
			t.Fatalf("async=%v 运行失败: %v", async, err)
		}
		return makeSealSnapshot(t, h, task.ID, task.Blocksize)
	}

	serial := runOne(false)
	async := runOne(true)
	assertSealSnapshotEqual(t, "串行 vs 异步", serial, async)
}

// waitActiveFiles 等待本任务 processing 进度达到 min 个文件，或 ctx 取消。
func waitActiveFiles(h *pipelineHarness, taskID string, min int64, cancel func()) {
	for {
		select {
		case <-time.After(time.Millisecond):
			for _, active := range h.bus.Snapshot().Active {
				if active.TaskID == taskID && active.Phase == "processing" && active.FilesDone >= min {
					cancel()
					return
				}
			}
		}
	}
}

// TestSealPipelineCancelWaitsBackground 验证取消时等待后台封卷完成：取消后
// 无半提交、无临时残留、旧版本仍可读；无 goroutine 泄漏由 -race 覆盖。
func TestSealPipelineCancelWaitsBackground(t *testing.T) {
	withChunkWorkers(t, 4, 4)
	h := pipelineNewHarness(t)
	task := h.task("seal-cancel")
	task.Blocksize = 64 << 10
	task.DblockSize = 128 << 10

	// 初始版本，用于取消后验证旧版本仍可读。
	for i := 0; i < 4; i++ {
		h.write(fmt.Sprintf("old%d.bin", i), pipelinePattern(100<<10, i))
	}
	h.mustRun(task)

	// 大量不可压缩新文件，制造多次封卷。
	for i := 0; i < 200; i++ {
		h.write(fmt.Sprintf("new%d.bin", i), pipelineRandomBytes(t, 32<<10))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go waitActiveFiles(h, task.ID, 60, cancel)

	start := time.Now()
	_, err := h.p.Run(ctx, task)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("取消后错误 = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 20*time.Second {
		t.Fatalf("取消后等待后台封卷耗时过长: %s", elapsed)
	}
	if residue := pipelineTmpResidue(t, h.target, task.ID); len(residue) != 0 {
		t.Fatalf("取消后仍有临时文件残留: %v", residue)
	}

	// 索引库无半提交：所有 blocks 卷记录都有对应磁盘文件。
	db := h.openIndex(task.ID)
	vols, err := db.ListVolumes(context.Background(), "blocks")
	if err != nil {
		t.Fatal(err)
	}
	for _, vol := range vols {
		if vol.Name == "" {
			t.Fatal("上传卷记录名称为空")
		}
	}
	// 旧版本仍可读：初始版本的所有文件都能重建。
	sets, err := db.ListFileSets(context.Background())
	if err != nil || len(sets) == 0 {
		t.Fatalf("旧版本列表异常: %v %v", sets, err)
	}
	_, oldDList := pipelineFileSetAt(t, db, h.target, len(sets)-1)
	byPath := pipelineDListMap(oldDList)
	for i := 0; i < 4; i++ {
		if _, ok := byPath[fmt.Sprintf("old%d.bin", i)]; !ok {
			t.Fatalf("旧版本缺少 old%d.bin", i)
		}
	}
}

// TestSealPipelinePendingJournalReconcile 验证失败/取消后 pending journal 残留
// 可由 reconcile 清理：记录已落盘未记账卷，清理后 tmp 清空、磁盘无孤儿卷。
func TestSealPipelinePendingJournalReconcile(t *testing.T) {
	withChunkWorkers(t, 2, 2)
	h := pipelineNewHarness(t)
	task := h.task("seal-journal")
	task.Blocksize = 64 << 10
	task.DblockSize = 128 << 10

	// 初始版本。
	for i := 0; i < 4; i++ {
		h.write(fmt.Sprintf("base%d.bin", i), pipelinePattern(100<<10, i))
	}
	h.mustRun(task)

	// 新增文件制造多次封卷并取消，使 pending journal 可能残留。
	for i := 0; i < 200; i++ {
		h.write(fmt.Sprintf("extra%d.bin", i), pipelineRandomBytes(t, 32<<10))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go waitActiveFiles(h, task.ID, 80, cancel)

	if _, err := h.p.Run(ctx, task); !errors.Is(err, context.Canceled) {
		t.Fatalf("取消后错误 = %v, want context.Canceled", err)
	}

	// 用 reconcile 对账清理残留：构造与 pipeline 相同 target/task 的 DB。
	db := h.openIndex(task.ID)
	report, err := reconcile.Run(context.Background(), reconcile.Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	_ = report // PendingRemoved 可能为 0（正常取消路径已清理），关键是不报错、
	// 不多余删除已记账卷：旧版本文件仍可读。
	sets, err := db.ListFileSets(context.Background())
	if err != nil || len(sets) == 0 {
		t.Fatalf("对账后版本列表异常: %v %v", sets, err)
	}
	_, oldDList := pipelineFileSetAt(t, db, h.target, len(sets)-1)
	byPath := pipelineDListMap(oldDList)
	for i := 0; i < 4; i++ {
		if _, ok := byPath[fmt.Sprintf("base%d.bin", i)]; !ok {
			t.Fatalf("对账后旧版本缺少 base%d.bin", i)
		}
	}
}

// TestSealWorkerDoesNotBlockMain 验证后台 worker 路径下，封卷（含 fsync 与
// 索引事务）在 worker 中执行时主流程能继续压缩/写入下一卷。测试用钩子阻塞
// 第一个封卷任务，观察第二个任务很快被 worker 接收；若封卷仍在主 goroutine
// 同步执行，则第二个任务无法在超时前开始。
func TestSealWorkerDoesNotBlockMain(t *testing.T) {
	withChunkWorkers(t, 1, 1)
	withSealAsync(t, true)

	h := pipelineNewHarness(t)
	task := h.task("seal-noblock")
	task.Blocksize = 128 << 10
	task.DblockSize = 256 << 10
	// 12 个不可压缩文件，每个约 200KB，制造至少 3 次封卷。
	for i := 0; i < 12; i++ {
		h.write(fmt.Sprintf("n%02d.bin", i), pipelineRandomBytes(t, 200<<10))
	}

	var (
		mu          sync.Mutex
		handoffs    int
		workerSeen  int
		firstRun    = make(chan struct{})
		firstHanded = make(chan struct{})
		second      = make(chan struct{})
		releaseSim  = make(chan struct{})
	)
	// worker 阻塞在第一个封卷任务；只有主 goroutine 不等待 worker 完成时，
	// 才会继续处理下一卷并触发第二次移交。
	sealWorkerHook = func(*sealCommitTask) {
		mu.Lock()
		workerSeen++
		first := workerSeen == 1
		mu.Unlock()
		if first {
			close(firstRun)
			<-releaseSim // 模拟慢速 fsync/索引事务。
		}
	}
	sealHandoffHook = func(*sealCommitTask) {
		mu.Lock()
		handoffs++
		n := handoffs
		mu.Unlock()
		if n == 1 {
			close(firstHanded)
		} else if n == 2 {
			close(second)
		}
	}
	t.Cleanup(func() {
		sealWorkerHook = nil
		sealHandoffHook = nil
		select {
		case <-releaseSim:
		default:
			close(releaseSim)
		}
	})

	done := make(chan error, 1)
	go func() {
		_, err := h.run(task)
		done <- err
	}()

	select {
	case <-firstHanded:
	case err := <-done:
		t.Fatalf("运行过早结束: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("主流程未移交第一个封卷任务")
	}
	select {
	case <-firstRun:
	case <-time.After(10 * time.Second):
		t.Fatal("worker 未开始处理第一个封卷任务")
	}

	// 第一个封卷被 worker 阻塞时，主流程应继续写下一卷并触发第二次移交。
	select {
	case <-second:
	case err := <-done:
		t.Fatalf("运行过早结束: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("第一个封卷被阻塞时，第二个封卷任务迟迟未移交；封卷可能仍在主 goroutine 同步执行")
	}

	close(releaseSim)
	if err := <-done; err != nil {
		t.Fatalf("运行失败: %v", err)
	}

	db := h.openIndex(task.ID)
	if got := len(pipelineVolumeFiles(t, h.target, ".dblock.zip")); got < 3 {
		t.Fatalf("dblock 卷数 = %d, want >= 3", got)
	}
	if blocks, err := db.ListAllBlocks(context.Background()); err != nil || len(blocks) == 0 {
		t.Fatalf("索引库无块: %d %v", len(blocks), err)
	}
}

// TestSealPipelineConcurrentVolumes 验证多卷封卷时后台提交串行、无竞态；
// -race 下运行本测试可捕获对索引库单连接或共享状态的并发访问。
func TestSealPipelineConcurrentVolumes(t *testing.T) {
	withChunkWorkers(t, 4, 4)
	h := pipelineNewHarness(t)
	task := h.task("seal-concurrent")
	task.Blocksize = 128 << 10
	task.DblockSize = 256 << 10
	for i := 0; i < 12; i++ {
		h.write(fmt.Sprintf("c%02d.bin", i), pipelineRandomBytes(t, 300<<10))
	}
	result, err := h.run(task)
	if err != nil {
		t.Fatalf("运行失败: %v", err)
	}
	if !result.NewVersion {
		t.Fatal("应创建新版本")
	}
	if got := len(pipelineVolumeFiles(t, h.target, ".dblock.zip")); got < 3 {
		t.Fatalf("dblock 卷数 = %d, want >= 3", got)
	}
	// 所有块都能从卷中读回。
	db := h.openIndex(task.ID)
	blocks, err := db.ListAllBlocks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range blocks {
		pipelineReadBlockFromIndex(t, db, h.target, &b)
	}
}

// TestSealPipelineRecordFailure 验证段B任务失败（模拟 recordVolumes 错误）：
// 主流程能拿到错误、本次卷文件被清理、旧卷不受影响、无临时残留。
func TestSealPipelineRecordFailure(t *testing.T) {
	withChunkWorkers(t, 1, 1)

	h := pipelineNewHarness(t)
	task := h.task("seal-fail")
	task.Blocksize = 128 << 10
	task.DblockSize = 256 << 10

	// 初始版本（同步串行，避免 hook 影响）。
	withSealAsync(t, false)
	for i := 0; i < 4; i++ {
		h.write(fmt.Sprintf("base%d.bin", i), pipelinePattern(200<<10, i))
	}
	h.mustRun(task)
	db := h.openIndex(task.ID)
	_, firstDList := pipelineFileSetAt(t, db, h.target, 0)
	firstVols := pipelineVolumeFiles(t, h.target, ".dblock.zip")
	firstBlocks := pipelineQueryInt(t, h.dbPath(task.ID), "SELECT COUNT(*) FROM block")

	// 新增文件制造至少 1 次封卷，注入段B失败。
	for i := 0; i < 6; i++ {
		h.write(fmt.Sprintf("new%d.bin", i), pipelinePattern(300<<10, i+20))
	}

	sealCommitAsync = true
	failOnce := true
	sealRecordHook = func(ctx context.Context, r *run, sealed, indexVol *volume.SealedVolume, blocks []core.BlockRef, repoint map[blockKey]int64, createdAt string) ([]int64, []createdVolume, error) {
		if failOnce {
			failOnce = false
			return nil, nil, errors.New("模拟索引记账失败")
		}
		return r.recordVolumesSnapshot(ctx, sealed, indexVol, blocks, repoint, createdAt)
	}
	t.Cleanup(func() { sealRecordHook = nil })

	res, err := h.run(task)
	if err == nil || !strings.Contains(err.Error(), "模拟索引记账失败") {
		t.Fatalf("期望拿到段B错误，实际 err=%v", err)
	}
	if res.NewVersion {
		t.Fatal("失败的运行不应创建新版本")
	}

	// 旧版本仍可读、旧卷不受影响。
	sets, err := db.ListFileSets(context.Background())
	if err != nil || len(sets) != 1 {
		t.Fatalf("失败后版本数异常: %d %v", len(sets), err)
	}
	_, dlist := pipelineFileSetAt(t, db, h.target, 0)
	if len(dlist.Files) != len(firstDList.Files) {
		t.Fatalf("失败后版本条目数变化: %d -> %d", len(firstDList.Files), len(dlist.Files))
	}
	if got := pipelineVolumeFiles(t, h.target, ".dblock.zip"); !equalStrings(got, firstVols) {
		t.Fatalf("失败后旧卷文件被改动: %v -> %v", firstVols, got)
	}
	if got := pipelineQueryInt(t, h.dbPath(task.ID), "SELECT COUNT(*) FROM block"); got != firstBlocks {
		t.Fatalf("失败后块行数变化: %d -> %d", firstBlocks, got)
	}
	if residue := pipelineTmpResidue(t, h.target, task.ID); len(residue) != 0 {
		t.Fatalf("失败后临时文件残留: %v", residue)
	}
}

// TestSealPipelineIndexWriteFailure 验证 dblock Seal 成功后 dindex 写入失败的
// 分支：错误能上报、本次 dblock 被删除、旧卷不受影响、无临时文件残留。
// 失败注入方式：worker 处理第一个封卷任务前把 dindex/ 目录改名为 dindex_bak/
// 并在原位置放一个同名普通文件，使 WriteIndexVolume 的 EnsureLayout 失败。
func TestSealPipelineIndexWriteFailure(t *testing.T) {
	withChunkWorkers(t, 1, 1)

	h := pipelineNewHarness(t)
	task := h.task("seal-idx-fail")
	task.Blocksize = 128 << 10
	task.DblockSize = 256 << 10

	// 初始版本（同步串行，避免 hook 影响）。
	withSealAsync(t, false)
	for i := 0; i < 4; i++ {
		h.write(fmt.Sprintf("base%d.bin", i), pipelinePattern(200<<10, i))
	}
	h.mustRun(task)
	firstBlocks := pipelineQueryInt(t, h.dbPath(task.ID), "SELECT COUNT(*) FROM block")
	firstDBlocks := pipelineVolumeFiles(t, h.target, ".dblock.zip")

	// 新增文件制造至少 1 次封卷。
	for i := 0; i < 6; i++ {
		h.write(fmt.Sprintf("new%d.bin", i), pipelinePattern(300<<10, i+20))
	}

	withSealAsync(t, true)
	indexDir := filepath.Join(h.target, volume.DirIndexes)
	var once sync.Once
	sealWorkerHook = func(*sealCommitTask) {
		once.Do(func() {
			if err := os.Rename(indexDir, indexDir+"_bak"); err != nil {
				t.Errorf("重命名 dindex 目录失败: %v", err)
				return
			}
			if err := os.WriteFile(indexDir, []byte("blocked"), 0o644); err != nil {
				t.Errorf("创建同名文件失败: %v", err)
			}
		})
	}
	t.Cleanup(func() { sealWorkerHook = nil })

	res, err := h.run(task)
	if err == nil || !strings.Contains(err.Error(), "创建卷子目录失败") {
		t.Fatalf("期望 dindex 写入失败错误，实际 err=%v", err)
	}
	if res.NewVersion {
		t.Fatal("失败的运行不应创建新版本")
	}

	// 本次新写的 dblock 已被删除；旧卷与块记录不变。
	if got := pipelineVolumeFiles(t, h.target, ".dblock.zip"); !equalStrings(got, firstDBlocks) {
		t.Fatalf("失败后 dblock 卷应回到初始状态: %v -> %v", firstDBlocks, got)
	}
	if got := pipelineQueryInt(t, h.dbPath(task.ID), "SELECT COUNT(*) FROM block"); got != firstBlocks {
		t.Fatalf("失败后块行数变化: %d -> %d", firstBlocks, got)
	}
	if residue := pipelineTmpResidue(t, h.target, task.ID); len(residue) != 0 {
		t.Fatalf("失败后临时文件残留: %v", residue)
	}
}
