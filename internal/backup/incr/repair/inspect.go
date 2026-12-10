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

// inspect 检查所有被版本引用的卷，定位坏 dblock 与坏 dindex/dlist。
func (r *runner) inspect(ctx context.Context) error {
	all, err := r.db.ListVolumes(ctx, "")
	if err != nil {
		return fmt.Errorf("读取卷列表失败: %w", err)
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
		if !fileVolumeIDs[vol.ID] {
			continue
		}
		st := r.inspectSimpleVolume(vol)
		r.fileVolumes = append(r.fileVolumes, st)
		r.volumesTotal++
		r.volumesChecked++
	}

	for _, vol := range byType["blocks"] {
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
			good:        make(map[string][]byte),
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
			iv, ok := r.volumeByID[link.IndexVolumeID]
			if !ok {
				r.report.Errors = append(r.report.Errors,
					fmt.Sprintf("数据卷 %s 关联的索引卷记录 %d 不存在", vol.Name, link.IndexVolumeID))
				continue
			}
			st := r.inspectSimpleVolume(iv)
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

// inspectSimpleVolume 检查 dindex/dlist 文件存在、大小与整体哈希。
func (r *runner) inspectSimpleVolume(vol index.RemoteVolume) *volumeState {
	st := &volumeState{vol: vol, referenced: true}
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
	hash, err := hashFile(r.ctx, path)
	if err != nil {
		st.bad = true
		st.problem = fmt.Sprintf("计算 SHA256 失败: %v", err)
		return st
	}
	st.hash = hash
	if vol.Hash != "" && vol.Hash != hash {
		st.bad = true
		st.problem = fmt.Sprintf("整体 SHA256 不一致：索引库 %s，实际 %s", vol.Hash, hash)
	}
	if st.bad && st.problem == "" {
		st.problem = "索引记录与实际文件不一致"
	}
	return st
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
func (r *runner) readDBlock(ctx context.Context, bv *blockVolumeState) error {
	expected := make(map[string]index.Block, len(bv.blocks))
	for _, block := range bv.blocks {
		expected[block.Hash] = block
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

	valid := make(map[string]bool, len(expected))
	for _, file := range zr.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		if strings.HasSuffix(file.Name, "/") || file.Name == "manifest.json" {
			continue
		}
		block, ok := expected[file.Name]
		if !ok {
			continue
		}
		data, readErr := readZipEntry(file, block.Size)
		if readErr == nil && (int64(len(data)) != block.Size || core.HashBase64(data) != block.Hash) {
			readErr = errors.New("内容哈希或大小不一致")
		}
		if readErr != nil {
			r.warn("数据卷 %s 的块 %s 读取失败: %v", bv.vol.Name, block.Hash, readErr)
			continue
		}
		valid[block.Hash] = true
	}
	for _, block := range bv.blocks {
		if !valid[block.Hash] {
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
		block, ok := expected[file.Name]
		if !ok || !valid[block.Hash] {
			continue
		}
		data, readErr := readZipEntry(file, block.Size)
		if readErr != nil {
			continue
		}
		bv.good[block.Hash] = data
	}
	return nil
}

// analyzeImpact 为坏 dblock 统计受影响的文件与版本。
func (r *runner) analyzeImpact(ctx context.Context) error {
	files := make(map[string]bool)
	versions := make(map[string]bool)
	for _, bv := range r.blockVolumes {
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

func sortedHashes(values map[string][]byte) []string {
	out := make([]string, 0, len(values))
	for hash := range values {
		out = append(out, hash)
	}
	sort.Strings(out)
	return out
}
