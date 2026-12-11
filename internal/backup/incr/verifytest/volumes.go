package verifytest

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
	"path/filepath"
	"sort"
	"strings"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
)

// verifyVolumeFile 记录磁盘上卷文件的实际大小与整体 SHA256。
type verifyVolumeFile struct {
	size int64
	hash string
}

// verifyDIndexResult 缓存 dindex 的读取结果，避免同一索引卷被重复解析。
type verifyDIndexResult struct {
	index *volume.DIndex
	err   error
}

// volumeBlocksQueryHook 在真正执行 ListBlocksByVolume 前调用；仅本包测试
// 用于统计每个卷的块列表查询次数。
var volumeBlocksQueryHook func(volumeID int64)

// blocksInVolume 返回卷内块列表，并在本次 run 内按卷 ID 缓存成功结果。
// checkDBlock 与每个关联 dindex 都需要同一份列表；校验只读，调用方不得
// 修改返回的切片。
func (v *verifier) blocksInVolume(volumeID int64) ([]index.Block, error) {
	v.cacheMu.Lock()
	if blocks, ok := v.volumeBlocks[volumeID]; ok {
		v.cacheMu.Unlock()
		return blocks, nil
	}
	v.cacheMu.Unlock()

	if volumeBlocksQueryHook != nil {
		volumeBlocksQueryHook(volumeID)
	}
	blocks, err := v.db.ListBlocksByVolume(v.ctx, volumeID)
	if err != nil {
		return nil, err
	}
	v.cacheMu.Lock()
	v.volumeBlocks[volumeID] = blocks
	v.cacheMu.Unlock()
	return blocks, nil
}

// forgetVolumeBlocks 在一个数据卷的 dblock/dindex 检查完成后释放块列表缓存，
// 把峰值内存限制在单个卷的块元数据规模。本次 run 后续不再查询该卷。
func (v *verifier) forgetVolumeBlocks(volumeID int64) {
	v.cacheMu.Lock()
	delete(v.volumeBlocks, volumeID)
	v.cacheMu.Unlock()
}

// checkReferencedVolumeFiles 校验选中版本引用到的卷文件：存在性、普通文件、
// 实际大小与整体 SHA256。
func (v *verifier) checkReferencedVolumeFiles(refs *verifyVersionRefs) error {
	for _, id := range sortedVolumeIDs(refs.volumeIDs) {
		if err := v.checkCtx(); err != nil {
			return err
		}
		vol := v.volumeByID[id]
		if vol == nil {
			v.errorf("索引库引用了不存在的卷记录 ID %d", id)
			continue
		}
		v.report.VolumesChecked++

		path, ok := v.volumePath(vol.Name)
		if !ok {
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				v.errorf("卷文件 %s（类型 %s）缺失", vol.Name, vol.Type)
			} else {
				v.errorf("无法访问卷文件 %s: %v", vol.Name, err)
			}
			continue
		}
		if !info.Mode().IsRegular() {
			v.errorf("卷路径 %s 不是普通文件", path)
			continue
		}

		size, hash, err := verifyHashFile(v.ctx, path)
		if err != nil {
			if ctxErr := v.ctx.Err(); ctxErr != nil {
				return verifyCancelError(ctxErr)
			}
			v.errorf("计算卷文件 %s 的 SHA256 失败: %v", vol.Name, err)
			continue
		}
		v.actualVolume[id] = verifyVolumeFile{size: size, hash: hash}

		if vol.Size > 0 && vol.Size != size {
			v.errorf("卷 %s 的大小与索引库不一致：索引库 %d，实际 %d",
				vol.Name, vol.Size, size)
		}
		if vol.Hash != "" && vol.Hash != hash {
			v.errorf("卷 %s 的整体 SHA256 与索引库不一致：索引库 %s，实际 %s",
				vol.Name, vol.Hash, hash)
		}
	}
	return nil
}

// checkDList 读取选中版本的 dlist，并比对 fileset 计数与 filelist 路径集合。
func (v *verifier) checkDList(fileset *index.FileSet, lookups []index.FileLookup) error {
	vol := v.volumeByID[fileset.VolumeID]
	if vol == nil {
		v.errorf("版本 %d 引用的清单卷记录 %d 不存在", fileset.ID, fileset.VolumeID)
		return nil
	}
	if vol.Type != "files" {
		v.errorf("版本 %d 的清单卷 %s 类型为 %q，期望 files", fileset.ID, vol.Name, vol.Type)
		return nil
	}
	if _, ok := v.actualVolume[vol.ID]; !ok {
		// 文件缺失/不可访问已在卷文件检查阶段报告。
		return nil
	}
	path, ok := v.volumePath(vol.Name)
	if !ok {
		return nil
	}

	dl, err := volume.ReadFileList(path)
	if err != nil {
		v.errorf("读取清单卷 %s 失败: %v", vol.Name, err)
		return nil
	}
	v.checkManifest(dl.Manifest, vol.Name, volume.VolumeTypeFiles)

	if dl.FileSet.FileCount != fileset.FileCount {
		v.errorf("清单卷 %s 的 file_count 为 %d，与索引库版本记录 %d 不一致",
			vol.Name, dl.FileSet.FileCount, fileset.FileCount)
	}
	if dl.FileSet.TotalSize != fileset.TotalSize {
		v.errorf("清单卷 %s 的 total_size 为 %d，与索引库版本记录 %d 不一致",
			vol.Name, dl.FileSet.TotalSize, fileset.TotalSize)
	}
	if dl.FileSet.Timestamp != fileset.Timestamp {
		v.warnf("清单卷 %s 的 timestamp %q 与索引库版本记录 %q 不一致",
			vol.Name, dl.FileSet.Timestamp, fileset.Timestamp)
	}
	if dl.FileSet.IsFull != fileset.IsFull {
		v.warnf("清单卷 %s 的 is_full 为 %v，与索引库版本记录 %v 不一致",
			vol.Name, dl.FileSet.IsFull, fileset.IsFull)
	}
	if fileset.SourceOS != "" && dl.Manifest.SourceOS != fileset.SourceOS {
		v.warnf("清单卷 %s 的 source_os %q 与索引库版本记录 %q 不一致",
			vol.Name, dl.Manifest.SourceOS, fileset.SourceOS)
	}
	var fileCount, totalSize int64
	for i := range dl.Files {
		if dl.Files[i].Type == "file" {
			fileCount++
			totalSize += dl.Files[i].Size
		}
	}
	if fileCount != dl.FileSet.FileCount {
		v.warnf("清单卷 %s 的 file_count %d 与 filelist 文件条目数 %d 不一致",
			vol.Name, dl.FileSet.FileCount, fileCount)
	}
	if totalSize != dl.FileSet.TotalSize {
		v.warnf("清单卷 %s 的 total_size %d 与 filelist 文件大小合计 %d 不一致",
			vol.Name, dl.FileSet.TotalSize, totalSize)
	}

	v.compareDListFiles(vol.Name, dl, lookups)
	return nil
}

// verifyFileKey 是 filelookup 与 filelist 的比对键。规格只要求 path/type 一致；
// 同一路径可能因内容/metadata 不同在索引库中出现多次，因此按重数比较。
type verifyFileKey struct {
	path string
	typ  string
}

func (v *verifier) compareDListFiles(volumeName string, dl *volume.DList, lookups []index.FileLookup) {
	dbCounts := make(map[verifyFileKey]int, len(lookups))
	for i := range lookups {
		key := verifyFileKey{path: lookups[i].Path, typ: lookups[i].Type}
		dbCounts[key]++
	}
	listCounts := make(map[verifyFileKey]int, len(dl.Files))
	for i := range dl.Files {
		key := verifyFileKey{path: dl.Files[i].Path, typ: dl.Files[i].Type}
		listCounts[key]++
	}

	keys := make([]verifyFileKey, 0, len(dbCounts)+len(listCounts))
	seen := make(map[verifyFileKey]bool, len(dbCounts)+len(listCounts))
	for key := range dbCounts {
		seen[key] = true
		keys = append(keys, key)
	}
	for key := range listCounts {
		if !seen[key] {
			keys = append(keys, key)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].path != keys[j].path {
			return keys[i].path < keys[j].path
		}
		return keys[i].typ < keys[j].typ
	})

	for _, key := range keys {
		dbCount := dbCounts[key]
		listCount := listCounts[key]
		switch {
		case dbCount == listCount:
		case listCount == 0:
			v.errorf("索引库版本中的条目 %q（%s）未出现在清单卷 %s 中",
				key.path, key.typ, volumeName)
		case dbCount == 0:
			v.errorf("清单卷 %s 中的条目 %q（%s）不在索引库版本中",
				volumeName, key.path, key.typ)
		default:
			v.errorf("条目 %q（%s）在清单卷 %s 中出现 %d 次，索引库中 %d 次",
				key.path, key.typ, volumeName, listCount, dbCount)
		}
	}
}

// loadIndexLinks 建立“数据卷 ID -> 覆盖它的索引卷”的反向映射。
func (v *verifier) loadIndexLinks() (map[int64][]index.RemoteVolume, error) {
	result := make(map[int64][]index.RemoteVolume)
	for i := range v.volumes {
		vol := v.volumes[i]
		if vol.Type != "index" {
			continue
		}
		links, err := v.db.ListIndexBlockLinks(v.ctx, vol.ID)
		if err != nil {
			return nil, err
		}
		for _, link := range links {
			if link.BlockVolumeID <= 0 {
				continue
			}
			result[link.BlockVolumeID] = append(result[link.BlockVolumeID], vol)
		}
	}
	for id := range result {
		list := result[id]
		sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
		result[id] = list
	}
	return result, nil
}

// checkDBlock 读取一个被引用的 dblock：manifest、zip 条目名/大小/内容哈希，
// 以及 block 表中该卷的块是否全部存在。
func (v *verifier) checkDBlock(vol *index.RemoteVolume) error {
	blocks, err := v.blocksInVolume(vol.ID)
	if err != nil {
		return err
	}
	expected := make(map[string]index.Block, len(blocks))
	for i := range blocks {
		block := blocks[i]
		if !verifyValidHash(block.Hash) {
			v.errorf("数据卷 %s 的块记录哈希 %q 无效", vol.Name, block.Hash)
			continue
		}
		if block.Size <= 0 {
			v.errorf("数据卷 %s 的块 %s 大小 %d 无效", vol.Name, block.Hash, block.Size)
		}
		if v.blocksize > 0 && block.Size > v.blocksize {
			v.errorf("数据卷 %s 的块 %s 大小 %d 超过索引库块大小 %d",
				vol.Name, block.Hash, block.Size, v.blocksize)
		}
		if existing, ok := expected[block.Hash]; ok && existing.Size != block.Size {
			v.errorf("数据卷 %s 的块 %s 在索引库中存在不同大小的重复记录",
				vol.Name, block.Hash)
			continue
		}
		expected[block.Hash] = block
	}

	if _, ok := v.actualVolume[vol.ID]; !ok {
		// 文件缺失/不可访问已在卷文件检查阶段报告。
		return nil
	}
	path, ok := v.volumePath(vol.Name)
	if !ok {
		return nil
	}

	zr, err := zip.OpenReader(path)
	if err != nil {
		v.errorf("打开数据卷 %s 失败: %v", vol.Name, err)
		return nil
	}
	defer func() { _ = zr.Close() }()

	var manifest *volume.Manifest
	seen := make(map[string]bool, len(expected))
	for _, file := range zr.File {
		if err := v.checkCtx(); err != nil {
			return err
		}
		if strings.HasSuffix(file.Name, "/") {
			v.warnf("数据卷 %s 包含目录条目 %s", vol.Name, file.Name)
			continue
		}
		if file.Name == "manifest.json" {
			if manifest != nil {
				v.errorf("数据卷 %s 包含重复的 manifest.json", vol.Name)
				continue
			}
			data, err := verifyReadZipEntry(file)
			if err != nil {
				v.errorf("读取数据卷 %s 的 manifest.json 失败: %v", vol.Name, err)
				continue
			}
			var parsed volume.Manifest
			if err := json.Unmarshal(data, &parsed); err != nil {
				v.errorf("解析数据卷 %s 的 manifest.json 失败: %v", vol.Name, err)
				continue
			}
			manifest = &parsed
			continue
		}

		block, ok := expected[file.Name]
		if !ok {
			v.errorf("数据卷 %s 包含索引库未记录的块条目 %s", vol.Name, file.Name)
			continue
		}
		if seen[file.Name] {
			v.errorf("数据卷 %s 包含重复的块条目 %s", vol.Name, file.Name)
			continue
		}
		seen[file.Name] = true

		data, err := verifyReadZipEntryLimit(file, block.Size)
		if err != nil {
			v.errorf("读取数据卷 %s 的块 %s 失败: %v", vol.Name, file.Name, err)
			continue
		}
		if int64(len(data)) != block.Size {
			v.errorf("数据卷 %s 的块 %s 大小为 %d，索引库记录为 %d",
				vol.Name, block.Hash, len(data), block.Size)
		}
		if actualHash := core.HashBase64(data); actualHash != block.Hash {
			v.errorf("数据卷 %s 的块 %s 内容哈希为 %s，与条目名不一致",
				vol.Name, block.Hash, actualHash)
			continue
		}
		v.report.BlocksChecked++
		// 哈希与大小都一致的内容才与 BlockReader 的读取结果等价；只有
		// blocklist 块会被保留，供 checkBlockListContents 复用。
		if int64(len(data)) == block.Size {
			v.cacheBlockListContent(vol.Name, block.Hash, data)
		}
	}

	if manifest == nil {
		v.errorf("数据卷 %s 缺少 manifest.json", vol.Name)
	} else {
		v.checkManifest(*manifest, vol.Name, volume.VolumeTypeBlocks)
	}

	if len(seen) < len(expected) {
		missing := make([]string, 0, len(expected)-len(seen))
		for hash := range expected {
			if !seen[hash] {
				missing = append(missing, hash)
			}
		}
		sort.Strings(missing)
		v.errorf("数据卷 %s 缺少 %d 个索引库记录的块：%s",
			vol.Name, len(missing), verifyHashPreview(missing))
	}
	return nil
}

// checkDIndex 读取一个 dindex，比对 vol/ 映射、块集合与 list/ 条目。
func (v *verifier) checkDIndex(idxVol index.RemoteVolume, blockVol *index.RemoteVolume) error {
	if idxVol.Type != "index" {
		v.errorf("索引卷 %s 的类型为 %q，期望 index", idxVol.Name, idxVol.Type)
		return nil
	}
	if _, ok := v.actualVolume[idxVol.ID]; !ok {
		// 文件缺失/不可访问已在卷文件检查阶段报告。
		return nil
	}

	result := v.readDIndex(&idxVol)
	if result.err != nil {
		v.errorf("读取索引卷 %s 失败: %v", idxVol.Name, result.err)
		return nil
	}
	idx := result.index
	v.checkManifest(idx.Manifest, idxVol.Name, volume.VolumeTypeIndex)

	if idx.Volume.Volume != blockVol.Name {
		v.errorf("索引卷 %s 映射的数据卷为 %q，关联记录为 %q",
			idxVol.Name, idx.Volume.Volume, blockVol.Name)
	}

	wantSize := blockVol.Size
	wantHash := blockVol.Hash
	if actual, ok := v.actualVolume[blockVol.ID]; ok {
		wantSize = actual.size
		wantHash = actual.hash
	}
	if idx.Volume.VolumeSize != wantSize {
		v.errorf("索引卷 %s 记录的 volume_size %d 与数据卷 %s 的大小 %d 不一致",
			idxVol.Name, idx.Volume.VolumeSize, blockVol.Name, wantSize)
	}
	switch {
	case wantHash == "":
		v.warnf("索引卷 %s 的 volume_hash 无法校验：数据卷 %s 没有整体哈希",
			idxVol.Name, blockVol.Name)
	case idx.Volume.VolumeHash != wantHash:
		v.errorf("索引卷 %s 记录的 volume_hash %s 与数据卷 %s 的整体哈希 %s 不一致",
			idxVol.Name, idx.Volume.VolumeHash, blockVol.Name, wantHash)
	}

	blocks, err := v.blocksInVolume(blockVol.ID)
	if err != nil {
		return err
	}
	expected := make(map[string]int64, len(blocks))
	for i := range blocks {
		if verifyValidHash(blocks[i].Hash) {
			expected[blocks[i].Hash] = blocks[i].Size
		}
	}

	seen := make(map[string]bool, len(idx.Volume.Blocks))
	for i := range idx.Volume.Blocks {
		ref := idx.Volume.Blocks[i]
		if !verifyValidHash(ref.Hash) {
			v.errorf("索引卷 %s 包含无效块哈希 %q", idxVol.Name, ref.Hash)
			continue
		}
		size, ok := expected[ref.Hash]
		if !ok {
			v.errorf("索引卷 %s 包含数据卷 %s 中不存在的块 %s",
				idxVol.Name, blockVol.Name, ref.Hash)
			continue
		}
		if ref.Size != size {
			v.errorf("索引卷 %s 的块 %s 大小 %d 与索引库 %d 不一致",
				idxVol.Name, ref.Hash, ref.Size, size)
		}
		if seen[ref.Hash] {
			v.errorf("索引卷 %s 重复记录块 %s", idxVol.Name, ref.Hash)
		}
		seen[ref.Hash] = true
	}
	if len(seen) < len(expected) {
		missing := make([]string, 0, len(expected)-len(seen))
		for hash := range expected {
			if !seen[hash] {
				missing = append(missing, hash)
			}
		}
		sort.Strings(missing)
		v.errorf("索引卷 %s 缺少 %d 个数据卷 %s 的块映射：%s",
			idxVol.Name, len(missing), blockVol.Name, verifyHashPreview(missing))
	}

	listHashes := make([]string, 0, len(idx.Lists))
	for hash := range idx.Lists {
		listHashes = append(listHashes, hash)
	}
	sort.Strings(listHashes)
	for _, hash := range listHashes {
		if core.HashBase64(idx.Lists[hash]) != hash {
			v.errorf("索引卷 %s 的 list 条目 %s 内容哈希不一致", idxVol.Name, hash)
		}
	}
	return nil
}

// readDIndex 按卷 ID 缓存 dindex 解析结果。
func (v *verifier) readDIndex(vol *index.RemoteVolume) *verifyDIndexResult {
	if cached, ok := v.dindexCache[vol.ID]; ok {
		return cached
	}
	result := &verifyDIndexResult{}
	path, ok := v.volumePath(vol.Name)
	if !ok {
		result.err = errors.New("卷文件名无效")
		v.dindexCache[vol.ID] = result
		return result
	}
	idx, err := volume.ReadIndexVolume(path)
	result.index = idx
	result.err = err
	v.dindexCache[vol.ID] = result
	return result
}

// checkDiskExtras 报告目标目录中匹配本任务卷名但不在 remotevolume 的文件。
// 只报告，不删除；同一任务的多余卷合并为一条汇总 warning。
func (v *verifier) checkDiskExtras() error {
	taskID := strings.TrimSpace(v.opts.Task.ID)
	if taskID == "" {
		return nil
	}
	// 卷分布在根目录（dlist）、dblock/ 与 dindex/ 三个位置；ScanLayout 只返回
	// 正式后缀的普通文件，并忽略不存在的子目录。
	files, err := volume.ScanLayout(v.target)
	if err != nil {
		return fmt.Errorf("读取目标目录 %s 失败: %w", v.target, err)
	}

	var dblock, dindex, dlist int
	var totalSize int64
	for _, file := range files {
		if err := v.checkCtx(); err != nil {
			return err
		}
		name := file.Name
		if !verifyVolumeFileName(taskID, name) {
			continue
		}
		if _, ok := v.volumeByName[name]; ok {
			continue
		}
		totalSize += file.Size
		switch {
		case strings.HasSuffix(name, ".dblock.zip"):
			dblock++
		case strings.HasSuffix(name, ".dindex.zip"):
			dindex++
		case strings.HasSuffix(name, ".dlist.zip"):
			dlist++
		}
	}

	count := dblock + dindex + dlist
	if count > 0 {
		v.warnf("目标目录存在 %d 个索引库未记录的卷（dlist %d / dblock %d / dindex %d，共 %s）（不自动删除）",
			count, dlist, dblock, dindex, verifyHumanSize(totalSize))
	}
	return nil
}

// verifyHumanSize 把字节数格式化为 B/KB/MB/GB，保留 1 位小数（B 不带小数）。
// 与 reconcile 的汇总 warning 使用同一套单位风格。
func verifyHumanSize(size int64) string {
	if size < 0 {
		size = 0
	}
	if size < 1024 {
		return fmt.Sprintf("%d B", size)
	}
	units := []string{"KB", "MB", "GB"}
	value := float64(size)
	for i, unit := range units {
		value /= 1024
		if value < 1024 || i == len(units)-1 {
			return fmt.Sprintf("%.1f %s", value, unit)
		}
	}
	return fmt.Sprintf("%d B", size)
}

// verifyVolumeFileName 判断文件名是否为本任务的增量卷。
func verifyVolumeFileName(taskID, name string) bool {
	if !strings.HasPrefix(name, taskID+"_") {
		return false
	}
	return strings.HasSuffix(name, ".dblock.zip") ||
		strings.HasSuffix(name, ".dindex.zip") ||
		strings.HasSuffix(name, ".dlist.zip")
}

// volumePath 把卷名转换为新布局下的正式路径，并拒绝路径穿越。
func (v *verifier) volumePath(name string) (string, bool) {
	if name == "" || name != filepath.Base(name) || strings.ContainsAny(name, `/\`) {
		v.errorf("卷记录的 name %q 不是合法文件名", name)
		return "", false
	}
	return volume.Path(v.target, name), true
}

// verifyHashFile 流式计算文件大小与整体 SHA256（base64url 无填充）。
// 每读取一个缓冲区检查一次 ctx，避免大卷校验期间无法取消。
func verifyHashFile(ctx context.Context, path string) (int64, string, error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = file.Close() }()

	hasher := sha256.New()
	buf := make([]byte, 1<<20)
	var size int64
	for {
		if err := ctx.Err(); err != nil {
			return 0, "", err
		}
		n, readErr := file.Read(buf)
		if n > 0 {
			_, _ = hasher.Write(buf[:n])
			size += int64(n)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return 0, "", readErr
		}
	}
	return size, base64.RawURLEncoding.EncodeToString(hasher.Sum(nil)), nil
}

// verifyReadZipEntry 读取一个 zip 条目；读取过程会校验 CRC。
func verifyReadZipEntry(file *zip.File) ([]byte, error) {
	reader, err := file.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	return io.ReadAll(reader)
}

// verifyReadZipEntryLimit 按索引记录的大小限制读取 zip 条目。最多读取
// limit+1 字节即可判断是否超限，避免损坏卷声明超大内容时耗尽内存。
func verifyReadZipEntryLimit(file *zip.File, limit int64) ([]byte, error) {
	if limit < 0 {
		return nil, fmt.Errorf("索引记录的块大小 %d 无效", limit)
	}
	reader, err := file.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("块内容超过索引记录的大小 %d 字节", limit)
	}
	return data, nil
}
