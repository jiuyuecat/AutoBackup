package volume

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"autobackup/internal/backup/incr/core"
)

// IndexVolume 是 dindex 中 vol/<dblock 名>.json 的内容。
//
// core.BlockRef 未定义 JSON tag（会被编码成 Hash/Size），而卷格式要求
// 小写 hash/size，因此这里通过 MarshalJSON/UnmarshalJSON 转换。
type IndexVolume struct {
	Volume     string          `json:"volume"`
	VolumeHash string          `json:"volume_hash"`
	VolumeSize int64           `json:"volume_size"`
	Blocks     []core.BlockRef `json:"blocks"`
}

// indexVolumeJSON 是 IndexVolume 的线上表示，字段顺序即编码顺序。
type indexVolumeJSON struct {
	Volume     string         `json:"volume"`
	VolumeHash string         `json:"volume_hash"`
	VolumeSize int64          `json:"volume_size"`
	Blocks     []blockRefJSON `json:"blocks"`
}

type blockRefJSON struct {
	Hash string `json:"hash"`
	Size int64  `json:"size"`
}

// MarshalJSON 输出 {"volume":...,"volume_hash":...,"volume_size":...,"blocks":[{"hash":...,"size":...}]}。
func (v IndexVolume) MarshalJSON() ([]byte, error) {
	blocks := make([]blockRefJSON, len(v.Blocks))
	for i, block := range v.Blocks {
		blocks[i] = blockRefJSON{Hash: block.Hash, Size: block.Size}
	}
	return json.Marshal(indexVolumeJSON{
		Volume:     v.Volume,
		VolumeHash: v.VolumeHash,
		VolumeSize: v.VolumeSize,
		Blocks:     blocks,
	})
}

// UnmarshalJSON 解析小写 hash/size 的块数组。
func (v *IndexVolume) UnmarshalJSON(data []byte) error {
	var wire indexVolumeJSON
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	blocks := make([]core.BlockRef, len(wire.Blocks))
	for i, block := range wire.Blocks {
		blocks[i] = core.BlockRef{Hash: block.Hash, Size: block.Size}
	}
	v.Volume = wire.Volume
	v.VolumeHash = wire.VolumeHash
	v.VolumeSize = wire.VolumeSize
	v.Blocks = blocks
	return nil
}

// DIndex 是读取 dindex 后的完整内容。
type DIndex struct {
	Manifest Manifest
	Volume   IndexVolume
	Lists    map[string][]byte
}

// WriteIndexOptions 是写索引卷的参数。
type WriteIndexOptions struct {
	TargetDir   string
	TaskID      string
	Blocksize   int64
	SourceOS    string
	Now         func() time.Time
	BlockVolume SealedVolume
	Blocks      []core.BlockRef
	ListItems   map[string][]byte
}

// WriteIndexVolume 写一个 dindex：manifest + vol/<dblock 名>.json + 每个
// blocklist 块的 list/<hash> 条目。
func WriteIndexVolume(opts WriteIndexOptions) (*SealedVolume, error) {
	if err := validateCommon(opts.TargetDir, opts.TaskID, opts.Blocksize, opts.SourceOS); err != nil {
		return nil, err
	}
	if opts.BlockVolume.Name == "" {
		return nil, fmt.Errorf("索引卷缺少对应的数据卷名")
	}
	if opts.BlockVolume.Name != filepath.Base(opts.BlockVolume.Name) ||
		strings.ContainsAny(opts.BlockVolume.Name, `/\`) {
		return nil, fmt.Errorf("数据卷名 %q 必须是文件名，不能包含路径", opts.BlockVolume.Name)
	}
	if opts.BlockVolume.Hash == "" {
		return nil, fmt.Errorf("数据卷 %s 缺少整体哈希", opts.BlockVolume.Name)
	}
	if opts.BlockVolume.Size < 0 {
		return nil, fmt.Errorf("数据卷 %s 的大小 %d 无效", opts.BlockVolume.Name, opts.BlockVolume.Size)
	}
	for hash, data := range opts.ListItems {
		if actual := core.HashBase64(data); actual != hash {
			return nil, fmt.Errorf("blocklist 块哈希不匹配：期望 %s，实际 %s", hash, actual)
		}
	}

	now := opts.Now
	if now == nil {
		now = time.Now
	}
	// dindex 落在 dindex/ 子目录，提前建好目录；失败时返回中文错误。
	if err := EnsureLayout(opts.TargetDir); err != nil {
		return nil, fmt.Errorf("创建卷子目录失败 %s: %w", opts.TargetDir, err)
	}

	name, err := allocateRandomName(opts.TargetDir, opts.TaskID, "i", dindexSuffix)
	if err != nil {
		return nil, err
	}

	blocks := make([]core.BlockRef, len(opts.Blocks))
	copy(blocks, opts.Blocks)
	indexVolume := IndexVolume{
		Volume:     opts.BlockVolume.Name,
		VolumeHash: opts.BlockVolume.Hash,
		VolumeSize: opts.BlockVolume.Size,
		Blocks:     blocks,
	}

	// 按哈希排序写入，保证同一批输入产生的卷字节稳定（便于测试与对账）。
	hashes := make([]string, 0, len(opts.ListItems))
	for hash := range opts.ListItems {
		hashes = append(hashes, hash)
	}
	sort.Strings(hashes)

	manifest := newManifest(VolumeTypeIndex, opts.TaskID, opts.SourceOS, opts.Blocksize, now())
	volEntry := "vol/" + opts.BlockVolume.Name + ".json"

	return writeSealedVolume(opts.TargetDir, name, manifest, func(sink *zipSink) error {
		if err := sink.addJSON(volEntry, indexVolume); err != nil {
			return err
		}
		for _, hash := range hashes {
			if err := sink.addEntry("list/"+hash, opts.ListItems[hash]); err != nil {
				return err
			}
		}
		return nil
	})
}

// ReadIndexVolume 读取并校验一个 dindex。
//
// vol/ 下必须恰好有一个映射文件；list/ 条目内容会重新计算哈希校验。
func ReadIndexVolume(path string) (*DIndex, error) {
	zr, err := openZip(path, "索引卷")
	if err != nil {
		return nil, err
	}
	defer func() { _ = zr.Close() }()

	manifest, err := readManifest(&zr.Reader, path, VolumeTypeIndex)
	if err != nil {
		return nil, err
	}

	var vol *IndexVolume
	lists := make(map[string][]byte)
	for _, file := range zr.File {
		name := file.Name
		switch {
		case name == manifestName:
			continue
		case strings.HasSuffix(name, "/"):
			// 目录条目不是本格式的一部分，忽略。
			continue
		case strings.HasPrefix(name, "vol/") && strings.HasSuffix(name, ".json"):
			if vol != nil {
				return nil, fmt.Errorf("索引卷 %s 包含多个 vol/ 映射条目", path)
			}
			data, err := readZipEntry(file)
			if err != nil {
				return nil, err
			}
			var parsed IndexVolume
			if err := unmarshalJSON(name, data, &parsed); err != nil {
				return nil, fmt.Errorf("解析索引卷 %s 的 %s 失败: %w", path, name, err)
			}
			vol = &parsed
		case strings.HasPrefix(name, "list/"):
			hash := strings.TrimPrefix(name, "list/")
			if hash == "" {
				return nil, fmt.Errorf("索引卷 %s 包含空的 list 条目名", path)
			}
			if _, exists := lists[hash]; exists {
				return nil, fmt.Errorf("索引卷 %s 包含重复的 list 条目 %s", path, hash)
			}
			data, err := readZipEntry(file)
			if err != nil {
				return nil, err
			}
			if actual := core.HashBase64(data); actual != hash {
				return nil, fmt.Errorf("索引卷 %s 的 blocklist 条目 %s 校验失败：实际哈希 %s", path, hash, actual)
			}
			lists[hash] = data
		default:
			return nil, fmt.Errorf("索引卷 %s 包含未知条目 %s", path, name)
		}
	}
	if vol == nil {
		return nil, fmt.Errorf("索引卷 %s 缺少 vol/ 映射条目", path)
	}
	if vol.Volume == "" {
		return nil, fmt.Errorf("索引卷 %s 的 vol/ 映射缺少 volume 字段", path)
	}
	if vol.Blocks == nil {
		vol.Blocks = []core.BlockRef{}
	}

	return &DIndex{Manifest: manifest, Volume: *vol, Lists: lists}, nil
}
