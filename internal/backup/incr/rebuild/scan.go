package rebuild

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/volume"
)

// 卷内固定条目名（与 volume 包及 DEVELOPMENT 7.2 一致）。文件头读取只需要
// manifest.json 与 fileset.json，因此这里局部使用，避免为了排序读取整个
// filelist。
const (
	rebuildManifestEntry = "manifest.json"
	rebuildFilesetEntry  = "fileset.json"
)

// blockKey 与索引库 block 表唯一键 (hash,size) 对应。
type blockKey struct {
	hash string
	size int64
}

// blockCandidate 是块所在的一个数据卷候选；顺序按 dindex 创建时间排列。
type blockCandidate struct {
	volume string // dblock 文件名
}

// blockVolume 是一个 dblock 卷的磁盘信息。
type blockVolume struct {
	name      string
	size      int64
	digest    string
	createdAt string
}

// indexVolume 是一个 dindex 卷。data 为 nil 表示卷损坏或 manifest 不可信。
type indexVolume struct {
	name        string
	path        string
	size        int64
	digest      string
	createdAt   string
	data        *volume.DIndex
	blockVolume string // dindex 映射的 dblock 文件名；空表示映射缺失
	dbID        int64
}

// dlistVolume 是一个 dlist 卷及其排序键。
type dlistVolume struct {
	name      string
	path      string
	size      int64
	digest    string
	timestamp time.Time
	seq       int
}

// scanResult 是重建所需的全部只读卷信息。
type scanResult struct {
	blocksize     int64
	hashAlgorithm string
	compression   string

	dblocks    []*blockVolume
	indexes    []*indexVolume
	dlists     []*dlistVolume
	lists      map[string][]byte
	candidates map[blockKey][]blockCandidate

	warnings []string
}

// scanner 执行目标目录扫描；单 goroutine 使用。
type scanner struct {
	ctx       context.Context
	taskID    string
	targetDir string
	now       func() time.Time

	warnings []string
}

// scanVolumes 扫描目标目录中的正式卷、读取 dindex/dlist 文件头并建立
// 块候选映射。所有卷文件只读。
func scanVolumes(ctx context.Context, opt settings) (*scanResult, error) {
	s := &scanner{
		ctx:       ctx,
		taskID:    opt.taskID,
		targetDir: opt.targetDir,
		now:       opt.now,
	}
	return s.scan()
}

func (s *scanner) scan() (*scanResult, error) {
	names, err := s.collectNames()
	if err != nil {
		return nil, err
	}

	// dlist/dindex 体积小且必须登记真实哈希，第一遍完整计算。dblock 的
	// 整体哈希优先复用可读 dindex 的 VolumeHash（见 dblockDigest），避免
	// 为了填 remotevolume.hash 再整读一遍所有数据卷。
	fileInfo := make(map[string]struct {
		size   int64
		digest string
	}, len(names.indexes)+len(names.dlists))
	for _, group := range [][]string{names.indexes, names.dlists} {
		for _, name := range group {
			if err := s.ctx.Err(); err != nil {
				return nil, cancelError(err)
			}
			size, digest, err := hashFileContext(s.ctx, volume.Path(s.targetDir, name))
			if err != nil {
				if ctxErr := s.ctx.Err(); ctxErr != nil {
					return nil, cancelError(ctxErr)
				}
				return nil, fmt.Errorf("计算卷文件 %s 的 SHA256 失败: %w", name, err)
			}
			fileInfo[name] = struct {
				size   int64
				digest string
			}{size: size, digest: digest}
		}
	}

	result := &scanResult{
		lists:      make(map[string][]byte),
		candidates: make(map[blockKey][]blockCandidate),
	}

	if err := s.readDListHeaders(names.dlists, result, fileInfo); err != nil {
		return nil, err
	}
	if err := s.readDIndexes(names.indexes, result, fileInfo); err != nil {
		return nil, err
	}

	// dblock 记录：名称排序保证卷 ID 稳定。可读 dindex 且大小/哈希一致时
	// 直接复用其记录，否则回退到完整读取。
	claims := dblockHashClaims(result.indexes)
	sort.Strings(names.dblocks)
	for _, name := range names.dblocks {
		if err := s.ctx.Err(); err != nil {
			return nil, cancelError(err)
		}
		path := volume.Path(s.targetDir, name)
		info, err := os.Stat(path)
		if err != nil {
			if ctxErr := s.ctx.Err(); ctxErr != nil {
				return nil, cancelError(ctxErr)
			}
			return nil, fmt.Errorf("读取数据卷 %s 的大小失败: %w", name, err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("数据卷 %s 不是普通文件", name)
		}
		size := info.Size()
		digest, err := s.dblockDigest(name, path, size, claims)
		if err != nil {
			return nil, err
		}
		result.dblocks = append(result.dblocks, &blockVolume{
			name:   name,
			size:   size,
			digest: digest,
		})
	}
	sort.Slice(result.indexes, func(i, j int) bool { return result.indexes[i].name < result.indexes[j].name })

	if err := s.linkVolumes(result); err != nil {
		return nil, err
	}

	result.warnings = s.warnings
	return result, nil
}

// volumeNames 是目标目录中按类型分类的正式卷名。
type volumeNames struct {
	dblocks []string
	indexes []string
	dlists  []string
}

// collectNames 严格按本任务的卷命名规则筛选正式卷；临时卷、其他任务卷与
// 非法名字一律忽略。卷分布在根目录（dlist）、dblock/ 与 dindex/，由
// volume.ScanLayout 分类，缺失的子目录不会报错。
func (s *scanner) collectNames() (volumeNames, error) {
	var names volumeNames

	files, err := volume.ScanLayout(s.targetDir)
	if err != nil {
		return names, fmt.Errorf("读取备份目标目录 %s 失败: %w", s.targetDir, err)
	}
	for _, file := range files {
		if err := s.ctx.Err(); err != nil {
			return names, cancelError(err)
		}
		name := file.Name
		typ, ok := volume.Classify(name)
		if !ok || !volume.MatchTaskName(s.taskID, name) {
			if s.looksLikeVolume(name) {
				s.warn("忽略命名不符合增量卷格式的文件 %s", name)
			}
			continue
		}
		switch typ {
		case volume.TypeBlock:
			names.dblocks = append(names.dblocks, name)
		case volume.TypeIndex:
			names.indexes = append(names.indexes, name)
		case volume.TypeList:
			names.dlists = append(names.dlists, name)
		}
	}
	return names, nil
}

// looksLikeVolume 判断文件名是否像本任务的增量卷（用于对无法严格匹配的
// 文件给出警告）；临时文件不以正式后缀结尾，不会命中。
func (s *scanner) looksLikeVolume(name string) bool {
	if !strings.HasPrefix(name, s.taskID+"_") {
		return false
	}
	_, ok := volume.Classify(name)
	return ok
}

// readDListHeaders 读取每个 dlist 的 manifest/fileset 头，确定块大小与排序。
func (s *scanner) readDListHeaders(names []string, result *scanResult, fileInfo map[string]struct {
	size   int64
	digest string
}) error {
	for _, name := range names {
		if err := s.ctx.Err(); err != nil {
			return cancelError(err)
		}

		path := volume.Path(s.targetDir, name)
		manifest, fileset, err := readDListHeader(path)
		if err != nil {
			return fmt.Errorf("读取清单卷 %s 失败: %w", name, err)
		}
		if manifest.TaskID != s.taskID {
			return fmt.Errorf("清单卷 %s 的 manifest 任务 ID 为 %q，与任务 %q 不一致",
				name, manifest.TaskID, s.taskID)
		}
		if manifest.HashAlgorithm != core.HashAlgorithm {
			return fmt.Errorf("清单卷 %s 的哈希算法 %q 不受支持：期望 %s",
				name, manifest.HashAlgorithm, core.HashAlgorithm)
		}
		if manifest.Compression != core.Compression {
			return fmt.Errorf("清单卷 %s 的压缩方式 %q 不受支持：期望 %s",
				name, manifest.Compression, core.Compression)
		}
		if manifest.Blocksize <= 0 {
			return fmt.Errorf("清单卷 %s 的块大小 %d 无效", name, manifest.Blocksize)
		}
		if fileset.FileCount < 0 {
			return fmt.Errorf("清单卷 %s 的文件数 %d 无效", name, fileset.FileCount)
		}
		if fileset.TotalSize < 0 {
			return fmt.Errorf("清单卷 %s 的总大小 %d 无效", name, fileset.TotalSize)
		}

		switch {
		case result.blocksize == 0:
			result.blocksize = manifest.Blocksize
			result.hashAlgorithm = manifest.HashAlgorithm
			result.compression = manifest.Compression
		case manifest.Blocksize != result.blocksize:
			return fmt.Errorf("清单卷 %s 的块大小 %d 与其他版本 %d 不一致",
				name, manifest.Blocksize, result.blocksize)
		case manifest.HashAlgorithm != result.hashAlgorithm:
			return fmt.Errorf("清单卷 %s 的哈希算法 %q 与其他版本 %q 不一致",
				name, manifest.HashAlgorithm, result.hashAlgorithm)
		case manifest.Compression != result.compression:
			return fmt.Errorf("清单卷 %s 的压缩方式 %q 与其他版本 %q 不一致",
				name, manifest.Compression, result.compression)
		}

		timestamp, err := parseVersionTimestamp(fileset.Timestamp)
		if err != nil {
			return fmt.Errorf("清单卷 %s 的 fileset.timestamp %q 无效: %w",
				name, fileset.Timestamp, err)
		}
		seq, ok := volume.ParseDListSequence(s.taskID, name)
		if !ok {
			return fmt.Errorf("清单卷 %s 的序号无效", name)
		}
		info := fileInfo[name]
		result.dlists = append(result.dlists, &dlistVolume{
			name:      name,
			path:      path,
			size:      info.size,
			digest:    info.digest,
			timestamp: timestamp,
			seq:       seq,
		})
	}

	sort.SliceStable(result.dlists, func(i, j int) bool {
		left, right := result.dlists[i], result.dlists[j]
		if !left.timestamp.Equal(right.timestamp) {
			return left.timestamp.Before(right.timestamp)
		}
		if left.seq != right.seq {
			return left.seq < right.seq
		}
		return left.name < right.name
	})
	return nil
}

// readDIndexes 读取全部 dindex：建立 list 内容映射与块候选。
func (s *scanner) readDIndexes(names []string, result *scanResult, fileInfo map[string]struct {
	size   int64
	digest string
}) error {
	for _, name := range names {
		if err := s.ctx.Err(); err != nil {
			return cancelError(err)
		}

		info := fileInfo[name]
		idx := &indexVolume{
			name:   name,
			path:   volume.Path(s.targetDir, name),
			size:   info.size,
			digest: info.digest,
		}

		data, err := volume.ReadIndexVolume(idx.path)
		if err != nil {
			idx.createdAt = s.now().UTC().Format(time.RFC3339)
			s.warn("索引卷 %s 无法读取，已跳过其块映射: %v", name, err)
			result.indexes = append(result.indexes, idx)
			continue
		}
		idx.data = data
		idx.createdAt = data.Manifest.CreatedAt
		if idx.createdAt == "" {
			idx.createdAt = s.now().UTC().Format(time.RFC3339)
		}

		if data.Manifest.TaskID != s.taskID {
			s.warn("索引卷 %s 的 manifest 任务 ID 为 %q，与任务 %q 不一致，已忽略其块映射",
				name, data.Manifest.TaskID, s.taskID)
			idx.data = nil
			result.indexes = append(result.indexes, idx)
			continue
		}
		if data.Manifest.Blocksize != result.blocksize {
			s.warn("索引卷 %s 的块大小 %d 与清单卷 %d 不一致",
				name, data.Manifest.Blocksize, result.blocksize)
		}
		if data.Manifest.HashAlgorithm != result.hashAlgorithm {
			s.warn("索引卷 %s 的哈希算法 %q 与清单卷 %q 不一致",
				name, data.Manifest.HashAlgorithm, result.hashAlgorithm)
		}
		if data.Manifest.Compression != result.compression {
			s.warn("索引卷 %s 的压缩方式 %q 与清单卷 %q 不一致",
				name, data.Manifest.Compression, result.compression)
		}

		for hash, content := range data.Lists {
			if existing, ok := result.lists[hash]; ok {
				if !bytes.Equal(existing, content) {
					return fmt.Errorf("索引卷 %s 的 blocklist 条目 %s 与其他索引卷内容不一致", name, hash)
				}
				continue
			}
			result.lists[hash] = content
		}

		result.indexes = append(result.indexes, idx)
	}
	return nil
}

// linkVolumes 把 dindex 映射到 dblock、汇总块候选，并补全卷的创建时间。
func (s *scanner) linkVolumes(result *scanResult) error {
	blockByName := make(map[string]*blockVolume, len(result.dblocks))
	for _, block := range result.dblocks {
		blockByName[block.name] = block
	}

	// 先按 dindex 创建时间排序，再收集候选：同一块出现在多个卷时，
	// 候选列表的第一个就是最早的卷。
	ordered := make([]*indexVolume, 0, len(result.indexes))
	for _, idx := range result.indexes {
		if idx.data != nil {
			ordered = append(ordered, idx)
		}
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].createdAt != ordered[j].createdAt {
			return ordered[i].createdAt < ordered[j].createdAt
		}
		return ordered[i].name < ordered[j].name
	})

	mapped := make(map[string]bool)
	nowText := s.now().UTC().Format(time.RFC3339)
	for _, idx := range ordered {
		if err := s.ctx.Err(); err != nil {
			return cancelError(err)
		}

		blockName := idx.data.Volume.Volume
		if blockName == "" {
			s.warn("索引卷 %s 的 vol 映射缺少数据卷名", idx.name)
			continue
		}
		block, ok := blockByName[blockName]
		if !ok {
			s.warn("索引卷 %s 映射的数据卷 %s 不存在，已忽略其块映射", idx.name, blockName)
			continue
		}

		idx.blockVolume = blockName
		mapped[blockName] = true
		if block.createdAt == "" && idx.createdAt != "" {
			block.createdAt = idx.createdAt
		}
		if idx.data.Volume.VolumeSize != block.size {
			s.warn("索引卷 %s 记录的数据卷 %s 大小为 %d，磁盘实际 %d",
				idx.name, blockName, idx.data.Volume.VolumeSize, block.size)
		}
		if idx.data.Volume.VolumeHash != "" && idx.data.Volume.VolumeHash != block.digest {
			s.warn("索引卷 %s 记录的数据卷 %s 哈希与磁盘实际不一致", idx.name, blockName)
		}

		seen := make(map[blockKey]bool, len(idx.data.Volume.Blocks))
		for _, ref := range idx.data.Volume.Blocks {
			key := blockKey{hash: ref.Hash, size: ref.Size}
			if seen[key] {
				s.warn("索引卷 %s 重复记录块 %s（%d 字节）", idx.name, ref.Hash, ref.Size)
				continue
			}
			seen[key] = true
			if !validBlockHash(ref.Hash) {
				s.warn("索引卷 %s 包含无效块哈希 %q，已忽略", idx.name, ref.Hash)
				continue
			}
			if ref.Size <= 0 || ref.Size > result.blocksize {
				s.warn("索引卷 %s 的块 %s 大小 %d 无效，已忽略", idx.name, ref.Hash, ref.Size)
				continue
			}
			result.addCandidate(key, blockName)
		}
	}

	for _, block := range result.dblocks {
		if block.createdAt == "" {
			block.createdAt = nowText
		}
		if !mapped[block.name] {
			s.warn("数据卷 %s 缺少索引卷，无法重建其中的块", block.name)
		}
	}

	duplicates := 0
	for _, candidates := range result.candidates {
		if len(candidates) > 1 {
			duplicates++
		}
	}
	if duplicates > 0 {
		s.warn("发现 %d 个块在多个数据卷中重复，已记录在最早的数据卷", duplicates)
	}
	return nil
}

// addCandidate 追加一个候选卷，同一卷内重复的记录只保留一次。
func (r *scanResult) addCandidate(key blockKey, volumeName string) {
	for _, candidate := range r.candidates[key] {
		if candidate.volume == volumeName {
			return
		}
	}
	r.candidates[key] = append(r.candidates[key], blockCandidate{volume: volumeName})
}

func (s *scanner) warn(format string, args ...any) {
	s.warnings = append(s.warnings, fmt.Sprintf(format, args...))
}

// readDListHeader 只读取 dlist 的 manifest.json 与 fileset.json，供版本排序。
// filelist 由后续 volume.ReadFileList 逐版本读取，避免同时占用所有版本内存。
func readDListHeader(path string) (volume.Manifest, volume.FileSetInfo, error) {
	var manifest volume.Manifest
	var fileset volume.FileSetInfo

	zr, err := zip.OpenReader(path)
	if err != nil {
		return manifest, fileset, fmt.Errorf("打开 zip 失败: %w", err)
	}
	defer func() { _ = zr.Close() }()

	var manifestFile, filesetFile *zip.File
	for _, file := range zr.File {
		switch file.Name {
		case rebuildManifestEntry:
			if manifestFile != nil {
				return manifest, fileset, fmt.Errorf("包含重复的 %s", rebuildManifestEntry)
			}
			manifestFile = file
		case rebuildFilesetEntry:
			if filesetFile != nil {
				return manifest, fileset, fmt.Errorf("包含重复的 %s", rebuildFilesetEntry)
			}
			filesetFile = file
		}
	}
	if manifestFile == nil {
		return manifest, fileset, fmt.Errorf("缺少 %s", rebuildManifestEntry)
	}
	if filesetFile == nil {
		return manifest, fileset, fmt.Errorf("缺少 %s", rebuildFilesetEntry)
	}

	manifestData, err := readZipEntry(manifestFile)
	if err != nil {
		return manifest, fileset, err
	}
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		return manifest, fileset, fmt.Errorf("解析 %s 失败: %w", rebuildManifestEntry, err)
	}
	if manifest.Format != core.Format {
		return manifest, fileset, fmt.Errorf("格式 %q 不受支持：期望 %s", manifest.Format, core.Format)
	}
	if manifest.VolumeType != volume.VolumeTypeFiles {
		return manifest, fileset, fmt.Errorf("卷类型 %q 与预期 %q 不符",
			manifest.VolumeType, volume.VolumeTypeFiles)
	}

	filesetData, err := readZipEntry(filesetFile)
	if err != nil {
		return manifest, fileset, err
	}
	if err := json.Unmarshal(filesetData, &fileset); err != nil {
		return manifest, fileset, fmt.Errorf("解析 %s 失败: %w", rebuildFilesetEntry, err)
	}
	return manifest, fileset, nil
}

// readZipEntry 读取一个完整 zip 条目；读取过程会校验 CRC。
func readZipEntry(file *zip.File) ([]byte, error) {
	reader, err := file.Open()
	if err != nil {
		return nil, fmt.Errorf("打开 zip 条目 %s 失败: %w", file.Name, err)
	}
	defer func() { _ = reader.Close() }()
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("读取 zip 条目 %s 失败: %w", file.Name, err)
	}
	return data, nil
}

// parseVersionTimestamp 解析 fileset.timestamp；允许带小数秒的历史值。
func parseVersionTimestamp(value string) (time.Time, error) {
	if value == "" {
		return time.Time{}, errors.New("时间戳为空")
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if ts, err := time.Parse(layout, value); err == nil {
			return ts, nil
		}
	}
	return time.Time{}, fmt.Errorf("不是合法的 RFC3339 时间")
}

// hashFileContext 流式计算文件大小与整体 SHA256（base64url 无填充）。
func hashFileContext(ctx context.Context, path string) (int64, string, error) {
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

// validBlockHash 判断字符串是否为 base64url 无填充的 32 字节哈希。
func validBlockHash(hash string) bool {
	raw, err := base64.RawURLEncoding.DecodeString(hash)
	return err == nil && len(raw) == sha256.Size
}

// dblockHashClaim 是 dindex 对一个 dblock 的整体哈希/大小声明。
type dblockHashClaim struct {
	digest string
	size   int64
}

// dblockHashClaims 收集可读 dindex 对 dblock 的声明；不可读或 task_id
// 不匹配的索引卷（data=nil）不参与。
func dblockHashClaims(indexes []*indexVolume) map[string][]dblockHashClaim {
	claims := make(map[string][]dblockHashClaim)
	for _, idx := range indexes {
		if idx.data == nil {
			continue
		}
		name := idx.data.Volume.Volume
		if name == "" {
			continue
		}
		claims[name] = append(claims[name], dblockHashClaim{
			digest: idx.data.Volume.VolumeHash,
			size:   idx.data.Volume.VolumeSize,
		})
	}
	return claims
}

// trustedDBlockHash 在所有声明都可信（哈希非空且格式合法、大小与磁盘一致、
// 多个声明不冲突）时返回该哈希；否则要求调用方回退到完整读取。
func trustedDBlockHash(claims []dblockHashClaim, actualSize int64) (string, bool) {
	if len(claims) == 0 {
		return "", false
	}
	digest := ""
	for _, claim := range claims {
		if claim.digest == "" || !validBlockHash(claim.digest) || claim.size != actualSize {
			return "", false
		}
		if digest == "" {
			digest = claim.digest
			continue
		}
		if digest != claim.digest {
			return "", false
		}
	}
	return digest, true
}

// dblockDigest 返回 dblock 的整体 SHA256：优先复用可信 dindex 声明，
// 否则完整读取文件。
func (s *scanner) dblockDigest(name, path string, size int64, claims map[string][]dblockHashClaim) (string, error) {
	if digest, ok := trustedDBlockHash(claims[name], size); ok {
		return digest, nil
	}
	_, digest, err := hashFileContext(s.ctx, path)
	if err != nil {
		if ctxErr := s.ctx.Err(); ctxErr != nil {
			return "", cancelError(ctxErr)
		}
		return "", fmt.Errorf("计算卷文件 %s 的 SHA256 失败: %w", name, err)
	}
	return digest, nil
}

// knownBlockSizes 建立 hash -> 已知大小列表，用于错误信息。
func knownBlockSizes(candidates map[blockKey][]blockCandidate) map[string][]int64 {
	result := make(map[string][]int64)
	for key := range candidates {
		result[key.hash] = append(result[key.hash], key.size)
	}
	for hash := range result {
		sizes := result[hash]
		sort.Slice(sizes, func(i, j int) bool { return sizes[i] < sizes[j] })
		uniq := sizes[:0]
		for i, size := range sizes {
			if i == 0 || size != sizes[i-1] {
				uniq = append(uniq, size)
			}
		}
		result[hash] = uniq
	}
	return result
}

// formatSizes 把大小列表格式化为 "1, 2"。
func formatSizes(sizes []int64) string {
	items := make([]string, len(sizes))
	for i, size := range sizes {
		items[i] = strconv.FormatInt(size, 10)
	}
	return strings.Join(items, ", ")
}
