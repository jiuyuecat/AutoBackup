package volume

import (
	"archive/zip"
	"encoding/json"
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
	files := opts.Files
	if files == nil {
		files = []FileListRecord{}
	}

	manifest := newManifest(VolumeTypeFiles, opts.TaskID, opts.SourceOS, opts.Blocksize, now())
	return writeSealedVolume(opts.TargetDir, name, manifest, func(sink *zipSink) error {
		if err := sink.addJSON(filesetName, fileSet); err != nil {
			return err
		}
		return sink.addFileListJSON(filelistName, files)
	})
}

// addFileListJSON 以流式方式把文件记录数组编码为 JSON 并写入 zip 条目。
//
// 不能直接复用 addJSON：几十万条记录的 json.Marshal 会一次性分配数百 MB。
// 这里逐条编码后直接写入 zip 条目 writer，峰值内存只有一个记录的编码结果。
//
// 输出必须与 json.Marshal(records) 逐字节一致：
//   - nil 切片编码为 null，但调用方已把 nil 归一成空切片，这里对空切片写 [];
//   - 单条记录由 encoding/json 编码，字段顺序、转义、数字格式与整体编码相同；
//   - 分隔符只用 ","，不加任何空白或换行。
func (s *zipSink) addFileListJSON(name string, records []FileListRecord) error {
	header := &zip.FileHeader{Name: name, Method: zip.Deflate}
	writer, err := s.zw.CreateHeader(header)
	if err != nil {
		return fmt.Errorf("创建 zip 条目 %s 失败: %w", name, err)
	}

	if _, err := writer.Write([]byte{'['}); err != nil {
		return fmt.Errorf("写入 zip 条目 %s 失败: %w", name, err)
	}
	// 每条记录单独编码；data 只在本次迭代存活，随后即可被回收。
	for i := range records {
		data, err := json.Marshal(records[i])
		if err != nil {
			return fmt.Errorf("编码 %s 第 %d 条记录失败: %w", name, i, err)
		}
		if i > 0 {
			if _, err := writer.Write([]byte{','}); err != nil {
				return fmt.Errorf("写入 zip 条目 %s 失败: %w", name, err)
			}
		}
		if _, err := writer.Write(data); err != nil {
			return fmt.Errorf("写入 zip 条目 %s 失败: %w", name, err)
		}
	}
	if _, err := writer.Write([]byte{']'}); err != nil {
		return fmt.Errorf("写入 zip 条目 %s 失败: %w", name, err)
	}
	return nil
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
