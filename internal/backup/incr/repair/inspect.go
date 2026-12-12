package repair

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
	"strings"
	"sync"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
)

// blockKey 是块在 block 表中的唯一键 (hash, size)。同 hash 不同 size 的
// 记录必须分别处理，不能按纯 hash 合并。
type blockKey struct {
	hash string
	size int64
}

func keyOfBlock(block index.Block) blockKey {
	return blockKey{hash: block.Hash, size: block.Size}
}

// inspectTask 是一个实际会被校验的 dblock，以及它的块与索引关联；
// 这些信息在规划阶段一次性读好，校验阶段直接复用，保证分母与实际路径一致。
type inspectTask struct {
	vol    index.RemoteVolume
	blocks []index.Block
	links  []index.IndexBlockLink
}

// inspectPlan 是本轮真正会执行的校验工作集合。分母来自它，绝不在扫描过程中
// 跟随计数一起递增，否则进度条会恒为 100%。
type inspectPlan struct {
	files      []index.RemoteVolume
	blocks     []inspectTask
	indexCount int
}

// buildInspectPlan 按 inspect 相同的过滤规则预先算出待校验卷集合：
//   - 只校验被版本引用的 dlist；
//   - 只校验含块记录的 dblock；
//   - 只校验这些 dblock 关联、且索引库中有记录的 dindex，每个 ID 只算一次。
//
// 额外保留一个“收尾”名额（+1）：最后一个卷校验完后进度条不能满格，
// 因为后面还有影响分析与修复阶段，直到 Run 上报“完成”才补齐。
func (r *runner) buildInspectPlan(ctx context.Context, all []index.RemoteVolume) (*inspectPlan, error) {
	plan := &inspectPlan{}
	fileVolumeIDs := make(map[int64]bool)
	for _, set := range r.fileSets {
		fileVolumeIDs[set.VolumeID] = true
	}
	byType := make(map[string][]index.RemoteVolume)
	for _, vol := range all {
		byType[vol.Type] = append(byType[vol.Type], vol)
	}

	for _, vol := range byType["files"] {
		if fileVolumeIDs[vol.ID] {
			plan.files = append(plan.files, vol)
		}
	}

	indexIDs := make(map[int64]bool)
	for _, vol := range byType["blocks"] {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		blocks, err := r.db.ListBlocksByVolume(ctx, vol.ID)
		if err != nil {
			return nil, fmt.Errorf("读取数据卷 %s 的块失败: %w", vol.Name, err)
		}
		if len(blocks) == 0 {
			continue
		}
		links, err := r.db.ListIndexBlockLinksByBlockVolume(ctx, vol.ID)
		if err != nil {
			return nil, fmt.Errorf("读取数据卷 %s 的索引关联失败: %w", vol.Name, err)
		}
		plan.blocks = append(plan.blocks, inspectTask{vol: vol, blocks: blocks, links: links})
		for _, link := range links {
			if _, ok := r.volumeByID[link.IndexVolumeID]; ok {
				indexIDs[link.IndexVolumeID] = true
			}
		}
	}
	plan.indexCount = len(indexIDs)
	return plan, nil
}

// inspect 检查所有被版本引用的卷，定位坏 dblock 与坏 dindex/dlist。
func (r *runner) inspect(ctx context.Context) error {
	all, err := r.db.ListVolumes(ctx, "")
	if err != nil {
		return fmt.Errorf("读取卷列表失败: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, vol := range all {
		r.volumeByID[vol.ID] = vol
	}

	plan, err := r.buildInspectPlan(ctx, all)
	if err != nil {
		return err
	}
	// 固定分母：实际卷数 + 收尾阶段。计数只在下面单向递增。
	r.volumesTotal = len(plan.files) + len(plan.blocks) + plan.indexCount + 1
	for _, task := range plan.blocks {
		r.blocksTotal += len(task.blocks)
	}

	for _, vol := range plan.files {
		if err := ctx.Err(); err != nil {
			return err
		}
		st, err := r.inspectSimpleVolume(ctx, vol)
		if err != nil {
			return err
		}
		r.fileVolumes = append(r.fileVolumes, st)
		r.volumesChecked++
	}

	// 同一 dindex 可能被多个 dblock 引用；整文件读取+哈希只做一次，
	// 但关联仍逐条登记到每个 bv，修复阶段据此判断是否需要重建 dindex。
	inspectedIndexes := make(map[int64]*volumeState, plan.indexCount)
	countIndex := func(iv index.RemoteVolume) (*volumeState, error) {
		if st := inspectedIndexes[iv.ID]; st != nil {
			return st, nil
		}
		st, err := r.inspectSimpleVolume(ctx, iv)
		if err != nil {
			return nil, err
		}
		inspectedIndexes[iv.ID] = st
		r.indexVolumes = append(r.indexVolumes, st)
		r.volumesChecked++
		return st, nil
	}

	if inspectParallel && len(plan.blocks) > 1 {
		if err := r.inspectBlockVolumesParallel(ctx, plan.blocks, inspectedIndexes); err != nil {
			return err
		}
	} else {
		for _, task := range plan.blocks {
			if err := ctx.Err(); err != nil {
				return err
			}
			vol := task.vol
			bv := &blockVolumeState{
				volumeState: r.inspectBlockFile(vol),
				blocks:      task.blocks,
				goodKeys:    make(map[blockKey]bool),
				affected:    make(map[string]bool),
				versions:    make(map[string]bool),
			}
			r.blockVolumes = append(r.blockVolumes, bv)
			if err := r.readDBlock(ctx, bv); err != nil {
				return err
			}
			r.volumesChecked++
			r.blocksChecked += len(task.blocks)
			r.progress("校验数据卷", vol.Name)

			for _, link := range task.links {
				if err := ctx.Err(); err != nil {
					return err
				}
				iv, ok := r.volumeByID[link.IndexVolumeID]
				if !ok {
					r.addError("数据卷 %s 关联的索引卷记录 %d 不存在", vol.Name, link.IndexVolumeID)
					continue
				}
				if _, err := countIndex(iv); err != nil {
					return err
				}
				bv.indexVolumes = append(bv.indexVolumes, iv)
			}
		}
	}

	r.finalizeInspectReport()
	return nil
}

// inspectBlockVolumesParallel 并行校验多个 dblock 卷。DB 查询已在
// buildInspectPlan 中由主 goroutine 串行完成，这里 worker 只做纯 CPU/IO 的
// inspectBlockFile + readDBlock，不触碰 r 的任何共享可变字段。结果按任务
// 顺序回主 goroutine 汇总：警告回放、进度计数、dindex 去重校验与关联登记
// 均保持与串行实现逐条一致。
func (r *runner) inspectBlockVolumesParallel(ctx context.Context, tasks []inspectTask, inspectedIndexes map[int64]*volumeState) error {
	type blockResult struct {
		bv       *blockVolumeState
		warnings []inspectWarning
		err      error
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan int)
	results := make([]blockResult, len(tasks))
	workerCount := inspectWorkerCount()
	if workerCount > len(tasks) {
		workerCount = len(tasks)
	}

	var wg sync.WaitGroup
	for i := 0; i < workerCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if runCtx.Err() != nil {
					return
				}
				task := tasks[idx]
				bv := &blockVolumeState{
					volumeState: r.inspectBlockFile(task.vol),
					blocks:      task.blocks,
					goodKeys:    make(map[blockKey]bool),
					affected:    make(map[string]bool),
					versions:    make(map[string]bool),
				}
				var warnings []inspectWarning
				clone := r.inspectClone(&warnings)
				err := clone.readDBlock(runCtx, bv)
				results[idx] = blockResult{bv: bv, warnings: warnings, err: err}
				if err != nil {
					cancel()
					return
				}
			}
		}()
	}

	// 派发在独立 goroutine 中完成，主 goroutine 只负责按序收结果；取消时
	// 关闭 jobs 后等待所有 worker 退出，不留泄漏 goroutine。
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(jobs)
		for i := range tasks {
			select {
			case jobs <- i:
			case <-runCtx.Done():
				return
			}
		}
	}()
	wg.Wait()

	// 按任务顺序汇总，保证与串行实现逐字段一致。
	for i, res := range results {
		if err := ctx.Err(); err != nil {
			return err
		}
		if res.err != nil {
			return res.err
		}
		task := tasks[i]
		vol := task.vol
		bv := res.bv
		if bv == nil {
			return fmt.Errorf("校验数据卷 %s 未产生结果", vol.Name)
		}
		for _, w := range res.warnings {
			r.warn(w.format, w.args...)
		}
		r.blockVolumes = append(r.blockVolumes, bv)
		r.volumesChecked++
		r.blocksChecked += len(task.blocks)
		r.progress("校验数据卷", vol.Name)

		for _, link := range task.links {
			if err := ctx.Err(); err != nil {
				return err
			}
			iv, ok := r.volumeByID[link.IndexVolumeID]
			if !ok {
				r.addError("数据卷 %s 关联的索引卷记录 %d 不存在", vol.Name, link.IndexVolumeID)
				continue
			}
			// countIndex 在串行路径中是闭包，这里内联等价逻辑：同一个
			// dindex 整文件哈希只做一次，关联仍逐条登记到每个 bv。
			st := inspectedIndexes[iv.ID]
			if st == nil {
				var err error
				st, err = r.inspectSimpleVolume(ctx, iv)
				if err != nil {
					return err
				}
				inspectedIndexes[iv.ID] = st
				r.indexVolumes = append(r.indexVolumes, st)
				r.volumesChecked++
			}
			bv.indexVolumes = append(bv.indexVolumes, iv)
		}
	}
	return nil
}

// finalizeInspectReport 把校验得到的坏卷汇总进报告。inspect 与复用计划的
// 路径共用，保证两条路径产生相同的报告结构。
func (r *runner) finalizeInspectReport() {
	for _, fv := range r.fileVolumes {
		if fv.bad {
			r.addBadVolume(BadVolume{
				Name:    fv.vol.Name,
				Type:    fv.vol.Type,
				Problem: fv.problem,
			})
		}
	}
	for _, iv := range r.indexVolumes {
		if iv.bad {
			r.addBadVolume(BadVolume{
				Name:    iv.vol.Name,
				Type:    iv.vol.Type,
				Problem: iv.problem,
			})
		}
	}
	for _, bv := range r.blockVolumes {
		if !bv.bad {
			continue
		}
		// manifest 缺失/损坏且没有缺失块时无法通过补块修复；单独列为
		// 不可修复项，避免每轮都当作可重试的坏卷反复报告。
		if bv.manifestBad && len(bv.missing) == 0 {
			r.addUnrepairableManifest(bv)
			continue
		}
		r.addBadVolume(BadVolume{
			Name:    bv.vol.Name,
			Type:    bv.vol.Type,
			Problem: bv.problem,
			Blocks:  len(bv.missing),
		})
	}
}

// addUnrepairableManifest 记录一个 manifest 不可修复的卷，并追加一条
// 明确错误；同一卷在一次运行内只记录一次。
func (r *runner) addUnrepairableManifest(bv *blockVolumeState) {
	if !bv.manifestReported {
		bv.manifestReported = true
		if len(r.report.UnrepairableVolumes) < maxReportItems {
			r.report.UnrepairableVolumes = append(r.report.UnrepairableVolumes,
				fmt.Sprintf("%s: manifest 缺失或损坏，无法自动修复", bv.vol.Name))
		}
	}
	r.addError("数据卷 %s 的 manifest 缺失或损坏，无法自动修复，请重新备份或删除该卷",
		bv.vol.Name)
}

// reportUnrepairableManifests 在修复结束后补报仍然存在、且旧卷未被替换的
// manifest 问题；已被新卷替换的卷不再报告。
func (r *runner) reportUnrepairableManifests() {
	for _, bv := range r.blockVolumes {
		if !bv.manifestBad || bv.oldRemoved || bv.manifestReported {
			continue
		}
		r.addUnrepairableManifest(bv)
	}
}

// inspectSimpleVolume 检查 dindex/dlist 文件存在、大小与整体哈希。ctx 取消
// 属于整体中止，不记为坏卷。
func (r *runner) inspectSimpleVolume(ctx context.Context, vol index.RemoteVolume) (*volumeState, error) {
	st := &volumeState{vol: vol}
	path, err := volumePath(r.task.TargetPath, vol.Name)
	if err != nil {
		st.bad = true
		st.problem = err.Error()
		return st, nil
	}
	st.path = path
	info, err := os.Stat(path)
	if err != nil {
		st.bad = true
		if errors.Is(err, fs.ErrNotExist) {
			st.problem = "文件缺失"
		} else {
			st.problem = fmt.Sprintf("无法访问: %v", err)
		}
		return st, nil
	}
	if !info.Mode().IsRegular() {
		st.bad = true
		st.problem = "不是普通文件"
		return st, nil
	}
	st.exists = true
	st.actual = info.Size()
	if vol.Size > 0 && vol.Size != st.actual {
		st.bad = true
		st.problem = fmt.Sprintf("大小不一致：索引库 %d，实际 %d", vol.Size, st.actual)
	}
	hash, err := hashFile(ctx, path)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		st.bad = true
		st.problem = fmt.Sprintf("计算 SHA256 失败: %v", err)
		return st, nil
	}
	if vol.Hash != "" && vol.Hash != hash {
		st.bad = true
		st.problem = fmt.Sprintf("整体 SHA256 不一致：索引库 %s，实际 %s", vol.Hash, hash)
	}
	if st.bad && st.problem == "" {
		st.problem = "索引记录与实际文件不一致"
	}
	return st, nil
}

// inspectBlockFile 只检查 dblock 文件的存在/大小/类型；块内容由 readDBlock 校验。
func (r *runner) inspectBlockFile(vol index.RemoteVolume) volumeState {
	st := volumeState{vol: vol}
	path, err := volumePath(r.task.TargetPath, vol.Name)
	if err != nil {
		st.bad = true
		st.problem = err.Error()
		return st
	}
	st.path = path
	info, err := os.Stat(path)
	if err != nil {
		st.bad = true
		if errors.Is(err, fs.ErrNotExist) {
			st.problem = "文件缺失"
		} else {
			st.problem = fmt.Sprintf("无法访问: %v", err)
		}
		return st
	}
	if !info.Mode().IsRegular() {
		st.bad = true
		st.problem = "不是普通文件"
		return st
	}
	st.exists = true
	st.actual = info.Size()
	if vol.Size > 0 && vol.Size != st.actual {
		st.bad = true
		st.problem = fmt.Sprintf("大小不一致：索引库 %d，实际 %d", vol.Size, st.actual)
	}
	return st
}

// readDBlock 读取 dblock 内所有预期块并校验哈希。校验完成后不保留块内容，
// 只记录仍可读的块键；修复阶段按卷重新读取，保证最坏情况内存与单卷同阶。
//
// 块按 (hash, size) 索引：同一 hash 的不同大小记录必须分别校验，不能互相
// 覆盖；发现这类记录时记录 warning，不做静默合并。
func (r *runner) readDBlock(ctx context.Context, bv *blockVolumeState) error {
	byHash := blockKeysByHash(bv.blocks, func(hash string, first, size int64) {
		r.warn("数据卷 %s 的块 %s 存在同哈希不同大小的重复记录（%d 与 %d），将分别校验",
			bv.vol.Name, hash, first, size)
	})
	if !bv.exists {
		bv.missing = append(bv.missing, bv.blocks...)
		if bv.problem == "" {
			bv.problem = "文件缺失"
		}
		return nil
	}

	zr, err := zip.OpenReader(bv.path)
	if err != nil {
		bv.bad = true
		bv.problem = fmt.Sprintf("无法打开 zip: %v", err)
		bv.missing = append(bv.missing, bv.blocks...)
		return nil
	}
	defer func() { _ = zr.Close() }()

	r.checkDBlockManifest(zr, bv)

	valid := make(map[blockKey]bool, len(bv.blocks))
	// 预先筛出需要解压+哈希的条目。zip.File.Open() 只读取共享的
	// findBodyOffset/decompressor 元数据（只读），底层 *os.File 支持并发
	// ReadAt；每个条目有独立的 deflate reader 与 CRC 校验状态，可安全并行。
	// 结果按条目下标收集，主 goroutine 按序汇总，保证 valid/missing/goodKeys
	// 与警告顺序和串行实现逐字段一致。
	type entryJob struct {
		file *zip.File
		keys []blockKey
	}
	type entryResult struct {
		matched []blockKey
		readErr error
	}
	var jobs []entryJob
	for _, file := range zr.File {
		keys, ok := byHash[file.Name]
		if !ok || strings.HasSuffix(file.Name, "/") || file.Name == "manifest.json" {
			continue
		}
		jobs = append(jobs, entryJob{file: file, keys: keys})
	}
	results := make([]entryResult, len(jobs))

	if inspectParallel && len(jobs) > 1 {
		workers := inspectWorkerCount()
		if workers > len(jobs) {
			workers = len(jobs)
		}
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		jobCh := make(chan int)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := range jobCh {
					if runCtx.Err() != nil {
						return
					}
					job := jobs[j]
					matched, _, readErr := matchDBlockEntry(job.file, job.keys)
					results[j] = entryResult{matched: matched, readErr: readErr}
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(jobCh)
			for j := range jobs {
				select {
				case jobCh <- j:
				case <-runCtx.Done():
					return
				}
			}
		}()
		wg.Wait()
		if err := runCtx.Err(); err != nil {
			return err
		}
	} else {
		for j := range jobs {
			if err := ctx.Err(); err != nil {
				return err
			}
			job := jobs[j]
			matched, _, readErr := matchDBlockEntry(job.file, job.keys)
			results[j] = entryResult{matched: matched, readErr: readErr}
		}
	}

	// 按 zip 条目顺序汇总，与串行循环完全一致。
	for j, res := range results {
		if res.readErr != nil {
			r.warn("数据卷 %s 的块 %s 读取失败: %v", bv.vol.Name, jobs[j].file.Name, res.readErr)
			continue
		}
		for _, key := range res.matched {
			valid[key] = true
		}
	}
	for _, block := range bv.blocks {
		if !valid[keyOfBlock(block)] {
			bv.missing = append(bv.missing, block)
		}
	}
	if len(bv.missing) == 0 {
		return nil
	}
	bv.bad = true
	if bv.problem == "" {
		bv.problem = fmt.Sprintf("缺少或损坏 %d 个块", len(bv.missing))
	}

	// 只保留可读块的键；内容在修复该卷时按需重读。
	for key := range valid {
		bv.goodKeys[key] = true
	}
	return nil
}

// blockKeysByHash 按 (hash, size) 建索引；同 hash 不同 size 的脏数据分别
// 保留并回调告警，绝不静默合并。onDuplicate(first, size) 对每个 hash 只调用
// 一次（可为 nil）。
func blockKeysByHash(blocks []index.Block, onDuplicate func(hash string, first, size int64)) map[string][]blockKey {
	byHash := make(map[string][]blockKey, len(blocks))
	firstSize := make(map[string]int64, len(blocks))
	warned := make(map[string]bool)
	for _, block := range blocks {
		key := keyOfBlock(block)
		byHash[block.Hash] = append(byHash[block.Hash], key)
		if size, ok := firstSize[block.Hash]; ok {
			if size != block.Size && onDuplicate != nil && !warned[block.Hash] {
				warned[block.Hash] = true
				onDuplicate(block.Hash, size, block.Size)
			}
		} else {
			firstSize[block.Hash] = block.Size
		}
	}
	return byHash
}

// readGoodBlocks 在修复单个坏卷时重新读取仍可读的块内容。只在修复当前卷
// 时调用，返回的数据生命周期仅限这一次迁移；ctx 取消立即中止。
func (r *runner) readGoodBlocks(ctx context.Context, bv *blockVolumeState) (map[blockKey][]byte, error) {
	data := make(map[blockKey][]byte, len(bv.goodKeys))
	if len(bv.goodKeys) == 0 {
		return data, nil
	}
	if !bv.exists {
		return data, nil
	}
	zr, err := zip.OpenReader(bv.path)
	if err != nil {
		return nil, fmt.Errorf("重新打开数据卷 %s 失败: %w", bv.vol.Name, err)
	}
	defer func() { _ = zr.Close() }()

	byHash := blockKeysByHash(bv.blocks, nil)
	for _, file := range zr.File {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if file.Name == "manifest.json" || strings.HasSuffix(file.Name, "/") {
			continue
		}
		keys := make([]blockKey, 0, len(byHash[file.Name]))
		for _, key := range byHash[file.Name] {
			if bv.goodKeys[key] {
				keys = append(keys, key)
			}
		}
		if len(keys) == 0 {
			continue
		}
		matched, blob, err := matchDBlockEntry(file, keys)
		if err != nil {
			r.warn("数据卷 %s 的块 %s 重读失败: %v", bv.vol.Name, file.Name, err)
			continue
		}
		for _, key := range matched {
			data[key] = blob
		}
	}
	return data, nil
}

// maxManifestSize 限制 dblock 内 manifest.json 的读取大小，防止损坏卷
// 声明超大条目导致内存耗尽。
const maxManifestSize = 1 << 20

// checkDBlockManifest 校验 dblock 的 manifest 是否存在且关键字段正确。
// manifest 缺失或损坏无法通过补块修复，只记录问题；块内容仍继续校验。
func (r *runner) checkDBlockManifest(zr *zip.ReadCloser, bv *blockVolumeState) {
	var (
		manifest *volume.Manifest
		found    bool
		detail   string
	)
	for _, file := range zr.File {
		if file.Name != "manifest.json" {
			continue
		}
		if found {
			detail = "包含重复的 manifest.json"
			continue
		}
		found = true
		data, err := readZipEntry(file, maxManifestSize)
		if err != nil {
			detail = fmt.Sprintf("读取 manifest.json 失败: %v", err)
			continue
		}
		var parsed volume.Manifest
		if err := json.Unmarshal(data, &parsed); err != nil {
			detail = fmt.Sprintf("解析 manifest.json 失败: %v", err)
			continue
		}
		manifest = &parsed
	}

	switch {
	case !found:
		r.markManifestProblem(bv, "缺少 manifest.json")
	case detail != "":
		r.markManifestProblem(bv, detail)
	case manifest != nil:
		r.validateDBlockManifest(bv, *manifest)
	}
}

// validateDBlockManifest 校验 manifest 的关键字段。format/type/task_id/
// blocksize/hash_algorithm 属于硬错误；compression/source_os 只告警。
func (r *runner) validateDBlockManifest(bv *blockVolumeState, m volume.Manifest) {
	var problems []string
	if m.Format != core.Format {
		problems = append(problems, fmt.Sprintf("format=%q", m.Format))
	}
	if m.VolumeType != volume.VolumeTypeBlocks {
		problems = append(problems, fmt.Sprintf("volume_type=%q", m.VolumeType))
	}
	if r.task.ID != "" && m.TaskID != r.task.ID {
		problems = append(problems, fmt.Sprintf("task_id=%q", m.TaskID))
	}
	if m.Blocksize <= 0 {
		problems = append(problems, fmt.Sprintf("blocksize=%d", m.Blocksize))
	} else if r.task.Blocksize > 0 && m.Blocksize != r.task.Blocksize {
		problems = append(problems,
			fmt.Sprintf("blocksize=%d（期望 %d）", m.Blocksize, r.task.Blocksize))
	}
	if m.HashAlgorithm != core.HashAlgorithm {
		problems = append(problems, fmt.Sprintf("hash_algorithm=%q", m.HashAlgorithm))
	}
	if len(problems) > 0 {
		r.markManifestProblem(bv, strings.Join(problems, "，"))
		return
	}
	if m.Compression != core.Compression {
		r.warn("数据卷 %s 的 manifest compression=%q，期望 %q",
			bv.vol.Name, m.Compression, core.Compression)
	}
	if m.SourceOS != "windows" && m.SourceOS != "linux" {
		r.warn("数据卷 %s 的 manifest source_os=%q 无效", bv.vol.Name, m.SourceOS)
	}
}

// markManifestProblem 把 manifest 问题合并到卷的 problem，并标记为 bad。
// 每个卷只合并一次，避免同一问题重复堆积。
func (r *runner) markManifestProblem(bv *blockVolumeState, detail string) {
	bv.manifestBad = true
	bv.bad = true
	msg := "manifest 校验失败: " + detail
	if bv.problem == "" {
		bv.problem = msg
	} else if !strings.Contains(bv.problem, "manifest") {
		bv.problem += "；" + msg
	}
}

// matchDBlockEntry 读取一个 dblock 条目，返回内容与索引记录完全匹配的块键。
// 读取上限取该 hash 下所有记录的最大 size，避免为重复记录无上限读取。
func matchDBlockEntry(file *zip.File, keys []blockKey) ([]blockKey, []byte, error) {
	var maxSize int64
	for _, key := range keys {
		if key.size > maxSize {
			maxSize = key.size
		}
	}
	data, err := readZipEntry(file, maxSize)
	if err != nil {
		return nil, nil, err
	}
	actual := core.HashBase64(data)
	matched := make([]blockKey, 0, len(keys))
	for _, key := range keys {
		if key.size == int64(len(data)) && key.hash == actual {
			matched = append(matched, key)
		}
	}
	if len(matched) == 0 {
		return nil, nil, errors.New("内容哈希或大小不一致")
	}
	return matched, data, nil
}

// analyzeImpact 为坏 dblock 统计受影响的文件与版本。
func (r *runner) analyzeImpact(ctx context.Context) error {
	files := make(map[string]bool)
	versions := make(map[string]bool)
	for _, bv := range r.blockVolumes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !bv.bad {
			continue
		}
		if len(bv.missing) == 0 {
			continue
		}
		queryWhole := !bv.exists || len(bv.goodKeys) == 0
		if queryWhole {
			refs, err := r.db.ListFilesByVolume(ctx, bv.vol.ID)
			if err != nil {
				return err
			}
			r.addAffected(files, versions, refs)
			for _, ref := range refs {
				bv.affected[ref.Path] = true
			}
			for _, ref := range refs {
				bv.versions[ref.Timestamp] = true
			}
			r.addAffectedCountToBadVolume(bv.vol.Name, len(bv.affected))
			continue
		}
		for _, block := range bv.missing {
			if err := ctx.Err(); err != nil {
				return err
			}
			refs, err := r.db.ListFilesByBlock(ctx, block.ID)
			if err != nil {
				return err
			}
			r.addAffected(files, versions, refs)
			for _, ref := range refs {
				bv.affected[ref.Path] = true
				bv.versions[ref.Timestamp] = true
			}
		}
		r.addAffectedCountToBadVolume(bv.vol.Name, len(bv.affected))
	}
	r.finalizeAffected(files, versions)
	return nil
}

func (r *runner) addAffectedCountToBadVolume(name string, count int) {
	for i := range r.report.BadVolumes {
		if r.report.BadVolumes[i].Name == name {
			r.report.BadVolumes[i].AffectedFiles = count
			return
		}
	}
}

func (r *runner) addBadVolume(vol BadVolume) {
	for i := range r.report.BadVolumes {
		if r.report.BadVolumes[i].Name == vol.Name && r.report.BadVolumes[i].Type == vol.Type {
			if vol.AffectedFiles > r.report.BadVolumes[i].AffectedFiles {
				r.report.BadVolumes[i].AffectedFiles = vol.AffectedFiles
			}
			if vol.Problem != "" {
				r.report.BadVolumes[i].Problem = vol.Problem
			}
			if vol.Blocks > r.report.BadVolumes[i].Blocks {
				r.report.BadVolumes[i].Blocks = vol.Blocks
			}
			return
		}
	}
	r.report.BadVolumes = append(r.report.BadVolumes, vol)
}

func readZipEntry(file *zip.File, expectedSize int64) ([]byte, error) {
	if expectedSize < 0 {
		return nil, errors.New("块大小无效")
	}
	reader, err := file.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	data, err := io.ReadAll(io.LimitReader(reader, expectedSize+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > expectedSize {
		return nil, errors.New("块内容超过索引记录大小")
	}
	return data, nil
}

func hashFile(ctx context.Context, path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	hasher := sha256.New()
	buf := make([]byte, 1<<20)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, readErr := file.Read(buf)
		if n > 0 {
			_, _ = hasher.Write(buf[:n])
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return "", readErr
		}
	}
	return base64.RawURLEncoding.EncodeToString(hasher.Sum(nil)), nil
}

// sortedBlockKeys 按 (hash, size) 排序，保证写卷顺序稳定。
func sortedBlockKeys(values map[blockKey][]byte) []blockKey {
	out := make([]blockKey, 0, len(values))
	for key := range values {
		out = append(out, key)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].hash != out[j].hash {
			return out[i].hash < out[j].hash
		}
		return out[i].size < out[j].size
	})
	return out
}
