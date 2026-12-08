// Package volume 实现增量备份的 dblock / dindex / dlist 三类卷：
// 命名、manifest、临时文件写入、fsync 与原子改名，以及恢复/对账所需的读取。
//
// 卷格式见 docs/DEVELOPMENT.md 第 7.2 节。本包只负责单卷的字节级读写，
// 不感知索引库与任务编排；错误一律使用中文并带上下文。
package volume

import (
	"errors"
	"fmt"
	"time"

	"autobackup/internal/backup/incr/core"
)

// 卷类型，写入 manifest.volume_type，也用于读取时校验。
const (
	VolumeTypeBlocks = "blocks"
	VolumeTypeIndex  = "index"
	VolumeTypeFiles  = "files"
)

// 卷内固定条目名。
const (
	manifestName = "manifest.json"
	filesetName  = "fileset.json"
	filelistName = "filelist.json"
)

// Manifest 是每个卷根目录下的 manifest.json。
//
// 字段顺序即 JSON 编码顺序；created_at 使用 UTC RFC3339 秒级精度。
type Manifest struct {
	Format        string `json:"format"`
	VolumeType    string `json:"volume_type"`
	TaskID        string `json:"task_id"`
	SourceOS      string `json:"source_os"`
	CreatedAt     string `json:"created_at"`
	Blocksize     int64  `json:"blocksize"`
	HashAlgorithm string `json:"hash_algorithm"`
	Compression   string `json:"compression"`
}

// SealedVolume 描述一个已经原子改名到正式路径的卷。
//
// Hash 是整个卷文件（含 zip 中央目录）的 base64url(SHA256)，无填充。
type SealedVolume struct {
	Name string
	Path string
	Size int64
	Hash string
}

// ErrNoBlocks 表示 BlockWriter 中没有任何块，不能封卷。
var ErrNoBlocks = errors.New("没有待封卷的块")

// newManifest 组装 manifest；createdAt 会被转换为 UTC RFC3339。
func newManifest(volumeType, taskID, sourceOS string, blocksize int64, now time.Time) Manifest {
	return Manifest{
		Format:        core.Format,
		VolumeType:    volumeType,
		TaskID:        taskID,
		SourceOS:      sourceOS,
		CreatedAt:     now.UTC().Format(time.RFC3339),
		Blocksize:     blocksize,
		HashAlgorithm: core.HashAlgorithm,
		Compression:   core.Compression,
	}
}

// validateSourceOS 只接受规格定义的两个来源系统。
func validateSourceOS(sourceOS string) error {
	switch sourceOS {
	case "windows", "linux":
		return nil
	default:
		return fmt.Errorf("来源系统 %q 无效：必须是 windows 或 linux", sourceOS)
	}
}

// validateCommon 校验三个写入入口共享的参数。
func validateCommon(targetDir, taskID string, blocksize int64, sourceOS string) error {
	if targetDir == "" {
		return errors.New("卷目标目录不能为空")
	}
	if !validTaskID(taskID) {
		return fmt.Errorf("任务 ID %q 不能用作卷文件名", taskID)
	}
	if blocksize <= 0 {
		return fmt.Errorf("块大小 %d 无效：必须大于 0", blocksize)
	}
	return validateSourceOS(sourceOS)
}

// validTaskID 拒绝会在目标系统上产生非法文件名的任务 ID。
//
// 任务 ID 由 config 层做完整校验；这里只防路径穿越与跨平台非法字符，
// 避免卷写到目标目录之外或在 Windows 上无法创建。
func validTaskID(taskID string) bool {
	if taskID == "" {
		return false
	}
	for _, r := range taskID {
		switch {
		case r < 0x20, r == 0x7f:
			return false
		case r == '<', r == '>', r == ':', r == '"', r == '/', r == '\\', r == '|', r == '?', r == '*':
			return false
		}
	}
	return true
}
