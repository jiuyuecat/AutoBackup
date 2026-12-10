package repair

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
	"strings"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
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

	fileVolumeIDs := make(map[int64]bool)
	for _, set := range r.fileSets {
		fileVolumeIDs[set.VolumeID] = true
	}

	// 先收集 dblock，后续按 dblock 检查关联的 dindex。
	byType := make(map[string][]index.RemoteVolume)
	for _, vol := range all {
		byType[vol.Type] = append(byType[vol.Type], vol)
	}

	for _, vol := range byType["files"] {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !fileVolumeIDs[vol.ID] {
			continue
		}
		st, err := r.inspectSimpleVolume(ctx, vol)
		if err != nil {
			return err
		}
		r.fileVolumes = append(r.fileVolumes, st)
		r.volumesTotal++
		r.volumesChecked++
	}

	for _, vol := range byType["blocks"] {
		if err := ctx.Err(); err != nil {
			return err
		}
		blocks, err := r.db.ListBlocksByVolume(ctx, vol.ID)
		if err != nil {
			return fmt.Errorf("读取数据卷 %s 的块失败: %w", vol.Name, err)
		}
		if len(blocks) == 0 {
			continue
		}
		bv := &blockVolumeState{
			volumeState: r.inspectBlockFile(vol),
			blocks:      blocks,
			good:        make(map[blockKey][]byte),
			affected:    make(map[string]bool),
			versions:    make(map[string]bool),
		}
		r.blocksTotal += len(blocks)
		r.volumesTotal++
		r.blockVolumes = append(r.blockVolumes, bv)
		if err := r.readDBlock(ctx, bv); err != nil {
			return err
		}
		r.volumesChecked++
		r.blocksChecked += len(blocks)
		r.progress("校验数据卷", vol.Name)

		links, err := r.db.ListIndexBlockLinksByBlockVolume(ctx, vol.ID)
		if err != nil {
			return fmt.Errorf("读取数据卷 %s 的索引关联失败: %w", vol.Name, err)
		}
		for _, link := range links {
			if err := ctx.Err(); err != nil {
				return err
			}
			iv, ok := r.volumeByID[link.IndexVolumeID]
			if !ok {
				r.report.Errors = append(r.report.Errors,
					fmt.Sprintf("数据卷 %s 关联的索引卷记录 %d 不存在", vol.Name, link.IndexVolumeID))
				continue
			}
			st, err := r.inspectSimpleVolume(ctx, iv)
			if err != nil {
				return err
			}
			r.indexVolumes = append(r.indexVolumes, st)
			bv.indexVolumes = append(bv.indexVolumes, iv)
			r.volumesTotal++
			r.volumesChecked++
		}
	}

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
		if bv.bad {
			r.addBadVolume(BadVolume{
				Name:    bv.vol.Name,
				Type:    bv.vol.Type,
				Problem: bv.problem,
				Blocks:  len(bv.missing),
			})
		}
	}
	return nil
}

// inspectSimpleVolume 检查 dindex/dlist 文件存在、大小与整体哈希。ctx 取消
// 属于整体中止，不记为坏卷。
func (r *runner) inspectSimpleVolume(ctx context.Context, vol index.RemoteVolume) (*volumeState, error) {
	st := &volumeState{vol: vol, referenced: true}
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
	st.hash = hash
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
	st := volumeState{vol: vol, referenced: true}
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

// readDBlock 读取 dblock 内所有预期块并校验哈希。健康卷只校验、不保留块
// 内容；只有发现坏块时才重新读取可读块到 good，供源目录补块时迁移。
//
// 块按 (hash, size) 索引：同一 hash 的不同大小记录必须分别校验，不能互相
// 覆盖；发现这类记录时记录 warning，不做静默合并。
func (r *runner) readDBlock(ctx context.Context, bv *blockVolumeState) error {
	byHash := make(map[string][]blockKey, len(bv.blocks))
	firstSize := make(map[string]int64, len(bv.blocks))
	warned := make(map[string]bool)
	for _, block := range bv.blocks {
		key := keyOfBlock(block)
		byHash[block.Hash] = append(byHash[block.Hash], key)
		if size, ok := firstSize[block.Hash]; ok {
			if size != block.Size && !warned[block.Hash] {
				warned[block.Hash] = true
				r.warn("数据卷 %s 的块 %s 存在同哈希不同大小的重复记录（%d 与 %d），将分别校验",
					bv.vol.Name, block.Hash, size, block.Size)
			}
		} else {
			firstSize[block.Hash] = block.Size
		}
	}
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

	valid := make(map[blockKey]bool, len(bv.blocks))
	for _, file := range zr.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		keys, ok := byHash[file.Name]
		if !ok || strings.HasSuffix(file.Name, "/") || file.Name == "manifest.json" {
			continue
		}
		matched, _, readErr := matchDBlockEntry(file, keys)
		if readErr != nil {
			r.warn("数据卷 %s 的块 %s 读取失败: %v", bv.vol.Name, file.Name, readErr)
			continue
		}
		for _, key := range matched {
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

	// 坏卷才保留可读块内容，随后与源目录恢复的块一起迁移到新卷。
	for _, file := range zr.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		keys, ok := byHash[file.Name]
		if !ok || strings.HasSuffix(file.Name, "/") || file.Name == "manifest.json" {
			continue
		}
		matched, data, readErr := matchDBlockEntry(file, keys)
		if readErr != nil {
			continue
		}
		for _, key := range matched {
			if valid[key] {
				bv.good[key] = data
			}
		}
	}
	return nil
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
		queryWhole := !bv.exists || len(bv.good) == 0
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
