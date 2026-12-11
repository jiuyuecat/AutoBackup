package verifytest

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/fsutil"
)

// verifyVersionRefs 收集选中版本直接或间接引用的卷 ID。
type verifyVersionRefs struct {
	volumeIDs      map[int64]bool // 需要检查文件的卷（dlist/dblock/dindex）
	blockVolumeIDs map[int64]bool // 被块引用的数据卷
}

func (r *verifyVersionRefs) addVolume(id int64) {
	if id > 0 {
		r.volumeIDs[id] = true
	}
}

func (r *verifyVersionRefs) sortedBlockVolumeIDs() []int64 {
	return sortedVolumeIDs(r.blockVolumeIDs)
}

// verifyBlockSetInfo 缓存一个 blockset 的结构校验结果，供 blocklist 内容复核。
type verifyBlockSetInfo struct {
	id              int64
	length          int64
	blocks          []index.Block
	blockListHashes []index.BlockListHash
	blockListBlocks map[int]index.Block
	complete        bool // 全部 blocksetentry 都能解析到块记录
}

// checkFileLookups 逐个校验版本内文件，并收集其引用到的卷/块。
func (v *verifier) checkFileLookups(lookups []index.FileLookup, refs *verifyVersionRefs) (map[int64]*verifyBlockSetInfo, error) {
	infos := make(map[int64]*verifyBlockSetInfo)
	for i := range lookups {
		if err := v.checkCtx(); err != nil {
			return nil, err
		}
		f := &lookups[i]
		if _, err := v.checkFileLookup(f, infos, refs); err != nil {
			return nil, err
		}
	}
	return infos, nil
}

// checkFileLookup 校验一个 filelookup 的类型、元数据与块引用。
// 同一个 blockset 只做一次结构校验；重复使用时只校验文件大小。
func (v *verifier) checkFileLookup(f *index.FileLookup, infos map[int64]*verifyBlockSetInfo, refs *verifyVersionRefs) (*verifyBlockSetInfo, error) {
	if f.Path == "" {
		v.errorf("文件记录 %d 的路径为空", f.ID)
	}
	switch f.Type {
	case "file", "dir", "symlink":
	default:
		v.errorf("文件 %q 的类型 %q 无效（应为 file/dir/symlink）", f.Path, f.Type)
		return nil, nil
	}
	v.checkMeta(f)

	if f.BlocksetID == 0 {
		if f.Type == "file" {
			// 规格允许空文件用 NULL 表示（恢复时直接创建空文件）；非空文件
			// 没有块序列则无法还原。
			if f.Size != 0 {
				v.errorf("文件 %q 大小为 %d 但没有 blockset，无法还原内容", f.Path, f.Size)
			}
		} else if f.Size != 0 {
			v.warnf("%s %q 的大小为 %d，期望 0", f.Type, f.Path, f.Size)
		}
		return nil, nil
	}

	if info, ok := infos[f.BlocksetID]; ok {
		if f.Size != info.length {
			v.errorf("文件 %q 的大小 %d 与共享块序列 %d 的长度 %d 不一致",
				f.Path, f.Size, info.id, info.length)
		}
		return info, nil
	}

	bs, err := v.db.GetBlockSet(v.ctx, f.BlocksetID)
	if errors.Is(err, index.ErrNotFound) {
		v.errorf("文件 %q 引用的块序列 %d 不存在", f.Path, f.BlocksetID)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if f.Type != "file" {
		v.warnf("%s %q 关联了块序列 %d，非文件条目通常不应有块", f.Type, f.Path, bs.ID)
	}
	if bs.Length != f.Size {
		v.errorf("文件 %q 的大小 %d 与块序列 %d 的长度 %d 不一致",
			f.Path, f.Size, bs.ID, bs.Length)
	}

	entries, err := v.db.ListBlockSetEntries(v.ctx, bs.ID)
	if err != nil {
		return nil, err
	}

	info := &verifyBlockSetInfo{
		id:              bs.ID,
		length:          bs.Length,
		blocks:          make([]index.Block, 0, len(entries)),
		blockListBlocks: make(map[int]index.Block),
	}

	if bs.Length == 0 && len(entries) > 0 {
		v.errorf("空文件块序列 %d 不应包含数据块，实际 %d 个", bs.ID, len(entries))
	}
	expectedCount := -1
	if v.blocksize > 0 {
		expectedCount = int((bs.Length + v.blocksize - 1) / v.blocksize)
	}
	if expectedCount >= 0 && len(entries) != expectedCount {
		v.errorf("块序列 %d（长度 %d）应有 %d 个数据块，实际 %d 个",
			bs.ID, bs.Length, expectedCount, len(entries))
	}

	allFound := true
	var sum int64
	for i := range entries {
		entry := &entries[i]
		if entry.Idx != i {
			v.errorf("块序列 %d 的索引不连续：第 %d 条记录的 idx 为 %d", bs.ID, i, entry.Idx)
		}

		block, err := v.db.GetBlock(v.ctx, entry.BlockID)
		if errors.Is(err, index.ErrNotFound) {
			v.errorf("块序列 %d 的第 %d 个块记录 %d 不存在", bs.ID, i, entry.BlockID)
			allFound = false
			continue
		}
		if err != nil {
			return nil, err
		}
		if !verifyValidHash(block.Hash) {
			v.errorf("块序列 %d 的第 %d 个块哈希 %q 不是合法的 base64url(SHA256)",
				bs.ID, i, block.Hash)
		}
		if block.Size <= 0 {
			v.errorf("块 %s 的大小 %d 无效", block.Hash, block.Size)
		} else if v.blocksize > 0 && block.Size > v.blocksize {
			v.errorf("块 %s 的大小 %d 超过索引库块大小 %d", block.Hash, block.Size, v.blocksize)
		}
		if v.blocksize > 0 && expectedCount > 0 && i < expectedCount {
			want := v.blocksize
			if i == expectedCount-1 {
				want = bs.Length - int64(expectedCount-1)*v.blocksize
			}
			if block.Size != want {
				v.errorf("块序列 %d 的第 %d 个块 %s 大小为 %d，期望 %d",
					bs.ID, i, block.Hash, block.Size, want)
			}
		}
		sum += block.Size
		v.checkBlockVolume(block, refs)
		info.blocks = append(info.blocks, *block)
	}
	if allFound && expectedCount >= 0 && sum != bs.Length {
		v.errorf("块序列 %d 的块大小合计 %d 与文件长度 %d 不一致", bs.ID, sum, bs.Length)
	}
	info.complete = allFound && len(info.blocks) == len(entries)

	if err := v.checkBlockListHashes(info, bs, expectedCount, refs); err != nil {
		return nil, err
	}

	infos[bs.ID] = info
	return info, nil
}

// checkBlockListHashes 校验 blockset 的 blocklist 记录与块大小。
func (v *verifier) checkBlockListHashes(info *verifyBlockSetInfo, bs *index.BlockSet, expectedCount int, refs *verifyVersionRefs) error {
	hashes, err := v.db.ListBlockListHashes(v.ctx, bs.ID)
	if err != nil {
		return err
	}
	info.blockListHashes = hashes

	if bs.Length <= 0 {
		if len(hashes) > 0 {
			v.warnf("空文件块序列 %d 存在 %d 个 blocklist 块", bs.ID, len(hashes))
		}
		return nil
	}

	if v.blocksize > 0 {
		switch {
		case expectedCount == 1 && len(hashes) > 0:
			v.warnf("单块文件块序列 %d 不应有 blocklist", bs.ID)
		case expectedCount > 1 && len(hashes) == 0:
			v.warnf("多块文件块序列 %d 缺少 blocklist，无法从清单卷还原块顺序", bs.ID)
		}
		if expectedCount > 1 {
			total := int64(32) * int64(expectedCount)
			wantCount := int((total + v.blocksize - 1) / v.blocksize)
			if wantCount < 1 {
				wantCount = 1
			}
			if len(hashes) != wantCount {
				v.errorf("块序列 %d 应包含 %d 个 blocklist 块，实际 %d 个",
					bs.ID, wantCount, len(hashes))
			}
		}
	}

	for i := range hashes {
		h := &hashes[i]
		if h.Idx != i {
			v.errorf("块序列 %d 的 blocklist 索引不连续：第 %d 条记录的 idx 为 %d",
				bs.ID, i, h.Idx)
		}
		if !verifyValidHash(h.Hash) {
			v.errorf("块序列 %d 的第 %d 个 blocklist 哈希 %q 无效", bs.ID, i, h.Hash)
			continue
		}

		var (
			block index.Block
			found bool
		)
		if v.blocksize > 0 && expectedCount > 0 {
			total := int64(32) * int64(expectedCount)
			start := int64(h.Idx) * v.blocksize
			remain := total - start
			if remain <= 0 {
				v.errorf("块序列 %d 的 blocklist 索引 %d 超出数据块哈希序列", bs.ID, h.Idx)
				continue
			}
			wantSize := v.blocksize
			if remain < wantSize {
				wantSize = remain
			}
			b, err := v.db.FindBlock(v.ctx, h.Hash, wantSize)
			if errors.Is(err, index.ErrNotFound) {
				v.errorf("blocklist 块 %s（大小 %d）在索引库中不存在", h.Hash, wantSize)
				continue
			}
			if err != nil {
				return err
			}
			block = *b
			found = true
		} else {
			b, ok, err := v.findBlockByHash(h.Hash)
			if err != nil {
				return err
			}
			if ok {
				block = b
				found = true
			}
		}
		if !found {
			v.errorf("blocklist 块 %s 在索引库中不存在", h.Hash)
			continue
		}
		if block.Size <= 0 {
			v.errorf("blocklist 块 %s 的大小 %d 无效", block.Hash, block.Size)
		}
		v.checkBlockVolume(&block, refs)
		info.blockListBlocks[h.Idx] = block
	}
	return nil
}

// checkBlockVolume 校验块引用的远端卷记录。
func (v *verifier) checkBlockVolume(block *index.Block, refs *verifyVersionRefs) {
	vol := v.volumeByID[block.VolumeID]
	if vol == nil {
		v.errorf("块 %s 引用的卷记录 %d 不存在", block.Hash, block.VolumeID)
		return
	}
	if vol.Type != "blocks" {
		v.errorf("块 %s 引用的卷 %s 类型为 %q，不是 blocks", block.Hash, vol.Name, vol.Type)
		return
	}
	refs.blockVolumeIDs[vol.ID] = true
}

// findBlockByHash 在 blocksize 缺失时按哈希回退查找块（需要加载全部块）。
func (v *verifier) findBlockByHash(hash string) (index.Block, bool, error) {
	if !v.blockMapLoaded {
		v.blockMap = make(map[string]index.Block)
		for i := range v.volumes {
			vol := &v.volumes[i]
			if vol.Type != "blocks" {
				continue
			}
			blocks, err := v.db.ListBlocksByVolume(v.ctx, vol.ID)
			if err != nil {
				return index.Block{}, false, err
			}
			for _, block := range blocks {
				if _, exists := v.blockMap[block.Hash]; exists {
					continue
				}
				v.blockMap[block.Hash] = block
			}
		}
		v.blockMapLoaded = true
	}
	block, ok := v.blockMap[hash]
	return block, ok, nil
}

// verifyBlockKey 定位一个 dblock 内的块条目。缓存按卷名 + 块哈希区分，避免
// 索引库中同一哈希出现在多个卷时误用别处读到的内容。
type verifyBlockKey struct {
	volume string
	hash   string
}

// blockListContentHook 在 checkBlockListContents 取得 blocklist 块内容后调用，
// source 为 "cache"（复用 checkDBlock 已读取的内容）或 "disk"（BlockReader
// 回退读取）；仅本包测试用于确认 blocklist 块没有被重复读取。
var blockListContentHook func(source, hash string)

// collectBlockListHashes 在 checkDBlock 读取卷之前登记本次 run 需要复核内容的
// blocklist 块。只登记确实会进入内容比对的块，避免缓存无关数据。
func (v *verifier) collectBlockListHashes(infos map[int64]*verifyBlockSetInfo) {
	if v.blocksize <= 0 {
		return
	}
	for _, info := range infos {
		if !info.complete || len(info.blockListHashes) == 0 || len(info.blocks) == 0 {
			continue
		}
		rawLen := int64(len(info.blocks)) * sha256.Size
		for i := range info.blockListHashes {
			h := &info.blockListHashes[i]
			if !verifyValidHash(h.Hash) {
				continue
			}
			if _, ok := info.blockListBlocks[h.Idx]; !ok {
				continue
			}
			if int64(h.Idx)*v.blocksize >= rawLen {
				continue
			}
			v.blockListHashes[h.Hash] = true
		}
	}
}

// cacheBlockListContent 保存 checkDBlock 已读取并校验通过的 blocklist 块内容。
// 只有本次 run 需要复核的 blocklist 块会被保留，普通数据块读完即丢。
func (v *verifier) cacheBlockListContent(volumeName, hash string, data []byte) {
	if !v.blockListHashes[hash] {
		return
	}
	v.cacheMu.Lock()
	v.blockListCache[verifyBlockKey{volume: volumeName, hash: hash}] = data
	v.cacheMu.Unlock()
}

// cachedBlockListContent 取得本次 run 已缓存的 blocklist 块内容。
func (v *verifier) cachedBlockListContent(volumeName, hash string) ([]byte, bool) {
	v.cacheMu.Lock()
	data, ok := v.blockListCache[verifyBlockKey{volume: volumeName, hash: hash}]
	v.cacheMu.Unlock()
	return data, ok
}

// checkBlockListContents 复核 blocklist 块内容是否等于按顺序拼接的数据块哈希。
func (v *verifier) checkBlockListContents(infos map[int64]*verifyBlockSetInfo) error {
	ids := make([]int64, 0, len(infos))
	for id := range infos {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	// checkDBlock 已读取全部块内容，命中缓存时无需再打开 zip。整个 run 共用
	// 一个块读取器兜底：blocklist 块通常集中在少数 dblock 上，逐块
	// volume.ReadBlock 会反复打开 zip、解析中央目录。
	var reader *volume.BlockReader
	defer func() {
		if reader != nil {
			_ = reader.Close()
		}
	}()

	for _, id := range ids {
		if err := v.checkCtx(); err != nil {
			return err
		}
		info := infos[id]
		if !info.complete || v.blocksize <= 0 || len(info.blockListHashes) == 0 || len(info.blocks) == 0 {
			continue
		}

		var raw []byte
		valid := true
		for i := range info.blocks {
			decoded, err := base64.RawURLEncoding.DecodeString(info.blocks[i].Hash)
			if err != nil || len(decoded) != sha256.Size {
				valid = false
				break
			}
			raw = append(raw, decoded...)
		}
		if !valid {
			continue
		}

		for i := range info.blockListHashes {
			h := &info.blockListHashes[i]
			start := int64(h.Idx) * v.blocksize
			if start >= int64(len(raw)) {
				continue
			}
			end := start + v.blocksize
			if end > int64(len(raw)) {
				end = int64(len(raw))
			}
			expected := raw[start:end]

			block, ok := info.blockListBlocks[h.Idx]
			if !ok {
				continue
			}
			vol := v.volumeByID[block.VolumeID]
			if vol == nil {
				continue
			}
			if _, ok := v.actualVolume[block.VolumeID]; !ok {
				continue
			}
			if _, ok := v.volumePath(vol.Name); !ok {
				continue
			}
			if data, ok := v.cachedBlockListContent(vol.Name, h.Hash); ok {
				if blockListContentHook != nil {
					blockListContentHook("cache", h.Hash)
				}
				if !bytes.Equal(data, expected) {
					v.errorf("blocklist 块 %s 的内容与块序列 %d 的数据块哈希序列不一致", h.Hash, info.id)
				}
				continue
			}

			if reader == nil {
				var err error
				reader, err = volume.NewBlockReader(v.target)
				if err != nil {
					return err
				}
			}
			if blockListContentHook != nil {
				blockListContentHook("disk", h.Hash)
			}
			data, err := reader.ReadBlock(vol.Name, h.Hash)
			if err != nil {
				v.errorf("读取 blocklist 块 %s 失败: %v", h.Hash, err)
				continue
			}
			if !bytes.Equal(data, expected) {
				v.errorf("blocklist 块 %s 的内容与块序列 %d 的数据块哈希序列不一致", h.Hash, info.id)
			}
		}
	}
	return nil
}

// checkOrphanBlocks 统计未被任何块序列或 blocklist 引用的块。
func (v *verifier) checkOrphanBlocks() error {
	blocks, err := v.db.ListUnreferencedBlocks(v.ctx)
	if err != nil {
		return err
	}
	if len(blocks) > 0 {
		v.warnf("索引库中存在 %d 个未引用块（未被任何块序列或 blocklist 引用），可考虑对账/compact",
			len(blocks))
	}
	return nil
}

// checkMeta 校验 meta_json 可解析、meta_hash 与记录一致。
func (v *verifier) checkMeta(f *index.FileLookup) {
	if f.MetaJSON == "" {
		if f.MetaHash != "" {
			v.warnf("文件 %q 的 meta_hash 非空但 meta_json 为空", f.Path)
		}
		return
	}
	var meta fsutil.Meta
	if err := json.Unmarshal([]byte(f.MetaJSON), &meta); err != nil {
		v.warnf("文件 %q 的 meta_json 无法解析: %v", f.Path, err)
		return
	}
	if f.MetaHash != "" {
		if actual := core.HashBase64([]byte(f.MetaJSON)); actual != f.MetaHash {
			v.warnf("文件 %q 的 meta_hash 与 meta_json 不一致", f.Path)
		}
	}
	if meta.Type != "" && meta.Type != f.Type {
		v.warnf("文件 %q 的 meta_json 类型 %q 与记录类型 %q 不一致", f.Path, meta.Type, f.Type)
	}
	if meta.Size != f.Size {
		v.warnf("文件 %q 的 meta_json 大小 %d 与记录大小 %d 不一致", f.Path, meta.Size, f.Size)
	}
}

// verifyValidHash 判断字符串是否为 base64url 无填充的 SHA256。
func verifyValidHash(hash string) bool {
	if hash == "" {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(hash)
	return err == nil && len(raw) == sha256.Size
}

// verifyHashPreview 返回最多 3 个哈希的预览，避免错误信息过长。
func verifyHashPreview(hashes []string) string {
	const maxPreview = 3
	if len(hashes) <= maxPreview {
		return fmt.Sprintf("%v", hashes)
	}
	return fmt.Sprintf("%v 等 %d 个", hashes[:maxPreview], len(hashes))
}
