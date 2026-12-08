package volume

import (
	"archive/zip"
	"fmt"
	"strings"
	"time"
)

// FileSetInfo 是 dlist 中 fileset.json 的内容。
type FileSetInfo struct {
	Timestamp string `json:"timestamp"`
	IsFull    bool   `json:"is_full"`
	FileCount int64  `json:"file_count"`
	TotalSize int64  `json:"total_size"`
}

// FileListRecord 是 filelist.json 中的一个文件、目录或符号链接。
type FileListRecord struct {
	Path       string   `json:"path"`
	Type       string   `json:"type"`
	Size       int64    `json:"size"`
	MtimeNS    int64    `json:"mtime_ns"`
	Mode       uint32   `json:"mode"`
	Attrs      uint32   `json:"attrs"`
	UID        uint32   `json:"uid"`
	GID        uint32   `json:"gid"`
	LinkTarget string   `json:"link_target,omitempty"`
	BlockHash  string   `json:"blockhash,omitempty"`
	BlockLists []string `json:"blocklists,omitempty"`
}

// DList 是读取 dlist 后的完整内容。
type DList struct {
	Manifest Manifest
	FileSet  FileSetInfo
	Files    []FileListRecord
}

// WriteFileListOptions 是写清单卷的参数。
type WriteFileListOptions struct {
	TargetDir string
	TaskID    string
	Timestamp time.Time // 用于文件名（本地时间）与 fileset.timestamp（UTC）
	Blocksize int64
	SourceOS  string
	Now       func() time.Time
	FileSet   FileSetInfo
	Files     []FileListRecord
}

// WriteFileList 写一个 dlist：manifest + fileset.json + filelist.json。
//
// fileset.timestamp 始终由 Timestamp 的 UTC 形式覆盖，避免文件名与清单
// 记录的时刻不一致；Timestamp 为零值时使用 Now。
func WriteFileList(opts WriteFileListOptions) (*SealedVolume, error) {
	if err := validateCommon(opts.TargetDir, opts.TaskID, opts.Blocksize, opts.SourceOS); err != nil {
		return nil, err
	}

	now := opts.Now
	if now == nil {
		now = time.Now
	}
	ts := opts.Timestamp
	if ts.IsZero() {
		ts = now()
	}

	name, err := allocateDListName(opts.TargetDir, opts.TaskID, ts)
	if err != nil {
		return nil, err
	}

	fileSet := opts.FileSet
	fileSet.Timestamp = ts.UTC().Format(time.RFC3339)

	// 保证空列表编码为 [] 而不是 null，读取端无需额外分支。
	files := make([]FileListRecord, len(opts.Files))
	copy(files, opts.Files)

	manifest := newManifest(VolumeTypeFiles, opts.TaskID, opts.SourceOS, opts.Blocksize, now())
	return writeSealedVolume(opts.TargetDir, name, manifest, func(sink *zipSink) error {
		if err := sink.addJSON(filesetName, fileSet); err != nil {
			return err
		}
		return sink.addJSON(filelistName, files)
	})
}

// ReadFileList 读取并校验一个 dlist。
func ReadFileList(path string) (*DList, error) {
	zr, err := openZip(path, "清单卷")
	if err != nil {
		return nil, err
	}
	defer func() { _ = zr.Close() }()

	manifest, err := readManifest(&zr.Reader, path, VolumeTypeFiles)
	if err != nil {
		return nil, err
	}

	var filesetEntry, filelistEntry *zip.File
	for _, file := range zr.File {
		switch file.Name {
		case manifestName, "":
			continue
		case filesetName:
			if filesetEntry != nil {
				return nil, fmt.Errorf("清单卷 %s 包含重复的 %s", path, filesetName)
			}
			filesetEntry = file
		case filelistName:
			if filelistEntry != nil {
				return nil, fmt.Errorf("清单卷 %s 包含重复的 %s", path, filelistName)
			}
			filelistEntry = file
		default:
			if strings.HasSuffix(file.Name, "/") {
				continue
			}
			return nil, fmt.Errorf("清单卷 %s 包含未知条目 %s", path, file.Name)
		}
	}
	if filesetEntry == nil {
		return nil, fmt.Errorf("清单卷 %s 缺少 %s", path, filesetName)
	}
	if filelistEntry == nil {
		return nil, fmt.Errorf("清单卷 %s 缺少 %s", path, filelistName)
	}

	filesetData, err := readZipEntry(filesetEntry)
	if err != nil {
		return nil, err
	}
	var fileSet FileSetInfo
	if err := unmarshalJSON(filesetName, filesetData, &fileSet); err != nil {
		return nil, fmt.Errorf("解析清单卷 %s 的 %s 失败: %w", path, filesetName, err)
	}

	filelistData, err := readZipEntry(filelistEntry)
	if err != nil {
		return nil, err
	}
	var files []FileListRecord
	if err := unmarshalJSON(filelistName, filelistData, &files); err != nil {
		return nil, fmt.Errorf("解析清单卷 %s 的 %s 失败: %w", path, filelistName, err)
	}
	if files == nil {
		files = []FileListRecord{}
	}

	return &DList{Manifest: manifest, FileSet: fileSet, Files: files}, nil
}
