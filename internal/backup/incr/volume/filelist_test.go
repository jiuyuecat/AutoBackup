package volume

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"testing"
	"time"

	"autobackup/internal/backup/incr/core"
)

func TestWriteReadFileList(t *testing.T) {
	dir := t.TempDir()
	fixed := testNow()
	ts := time.Date(2026, 12, 8, 15, 4, 5, 0, time.Local)

	single := []byte("hello world")
	singleHash := core.HashBase64(single)
	multiLists := []string{
		core.HashBase64([]byte("0123456789abcdef0123456789abcdef")),
		core.HashBase64([]byte("fedcba9876543210fedcba9876543210")),
	}
	files := []FileListRecord{
		{
			Path:      "plugins/foo.jar",
			Type:      "file",
			Size:      int64(len(single)),
			MtimeNS:   1765000000123000000,
			Mode:      0o644,
			Attrs:     32,
			BlockHash: singleHash,
		},
		{
			Path:       "世界 地图/region r.0.0.mca",
			Type:       "file",
			Size:       10485760,
			MtimeNS:    1765000000456000000,
			Mode:       0o640,
			UID:        1000,
			GID:        1000,
			BlockLists: multiLists,
		},
		{
			Path:    "plugins",
			Type:    "dir",
			MtimeNS: 1765000000789000000,
			Mode:    0o755,
		},
		{
			Path:       "链接 名称",
			Type:       "symlink",
			MtimeNS:    1765000000111000000,
			LinkTarget: "../目标 目录",
		},
		{
			Path:    "empty.txt",
			Type:    "file",
			Size:    0,
			MtimeNS: 1765000000222000000,
			Mode:    0o600,
		},
	}
	fileSet := FileSetInfo{IsFull: true, FileCount: int64(len(files)), TotalSize: 12345678}

	opts := WriteFileListOptions{
		TargetDir: dir,
		TaskID:    "list-task",
		Timestamp: ts,
		Blocksize: 1048576,
		SourceOS:  "windows",
		Now:       func() time.Time { return fixed },
		FileSet:   fileSet,
		Files:     files,
	}
	vol, err := WriteFileList(opts)
	if err != nil {
		t.Fatalf("WriteFileList: %v", err)
	}

	wantName := "list-task_" + ts.Local().Format("20060102_150405") + ".dlist.zip"
	if vol.Name != wantName {
		t.Fatalf("dlist 文件名 = %q, want %q", vol.Name, wantName)
	}
	namePattern := regexp.MustCompile(`^list-task_\d{8}_\d{6}\.dlist\.zip$`)
	if !namePattern.MatchString(vol.Name) {
		t.Fatalf("dlist 文件名 %q 不符合格式", vol.Name)
	}
	if vol.Hash != fileHash(t, vol.Path) {
		t.Fatal("清单卷整体哈希与文件不一致")
	}
	if got := filepath.Dir(vol.Path); got != dir {
		t.Fatalf("dlist 应位于目标目录根目录，实际 %q", got)
	}
	assertTempClean(t, dir)

	entries := readZipEntries(t, vol.Path)
	if len(entries) != 3 {
		t.Fatalf("清单卷条目数 = %d, want 3: %v", len(entries), entries)
	}

	wantFileset := fmt.Sprintf(
		`{"timestamp":"%s","is_full":true,"file_count":5,"total_size":12345678}`,
		ts.UTC().Format(time.RFC3339))
	if got := string(entries[filesetName]); got != wantFileset {
		t.Fatalf("fileset.json 内容不符:\n got %s\nwant %s", got, wantFileset)
	}

	wantManifest := `{"format":"autobackup/1","volume_type":"files","task_id":"list-task",` +
		`"source_os":"windows","created_at":"2026-12-08T03:04:05Z","blocksize":1048576,` +
		`"hash_algorithm":"SHA256","compression":"zip"}`
	if got := string(entries[manifestName]); got != wantManifest {
		t.Fatalf("manifest 内容不符:\n got %s\nwant %s", got, wantManifest)
	}

	var raw []map[string]any
	if err := json.Unmarshal(entries[filelistName], &raw); err != nil {
		t.Fatalf("解析 filelist.json 失败: %v", err)
	}
	if len(raw) != len(files) {
		t.Fatalf("filelist 条目数 = %d, want %d", len(raw), len(files))
	}
	if _, ok := raw[0]["blockhash"]; !ok {
		t.Fatal("单块文件应写 blockhash")
	}
	if _, ok := raw[0]["blocklists"]; ok {
		t.Fatal("单块文件不应写 blocklists")
	}
	if _, ok := raw[1]["blockhash"]; ok {
		t.Fatal("多块文件不应写 blockhash")
	}
	if lists, ok := raw[1]["blocklists"].([]any); !ok || len(lists) != len(multiLists) {
		t.Fatalf("多块文件 blocklists = %v, want %v", raw[1]["blocklists"], multiLists)
	}
	if _, ok := raw[2]["blockhash"]; ok {
		t.Fatal("目录不应写 blockhash")
	}
	if _, ok := raw[2]["blocklists"]; ok {
		t.Fatal("目录不应写 blocklists")
	}
	if got := raw[3]["link_target"]; got != "../目标 目录" {
		t.Fatalf("符号链接 link_target = %v", got)
	}
	if _, ok := raw[4]["blockhash"]; ok {
		t.Fatal("空文件不应写 blockhash")
	}

	dl, err := ReadFileList(vol.Path)
	if err != nil {
		t.Fatalf("ReadFileList: %v", err)
	}
	wantManifestStruct := newManifest(VolumeTypeFiles, "list-task", "windows", 1048576, fixed)
	if dl.Manifest != wantManifestStruct {
		t.Fatalf("Manifest = %+v, want %+v", dl.Manifest, wantManifestStruct)
	}
	wantFileSet := FileSetInfo{
		Timestamp: ts.UTC().Format(time.RFC3339),
		IsFull:    true,
		FileCount: 5,
		TotalSize: 12345678,
	}
	if !reflect.DeepEqual(dl.FileSet, wantFileSet) {
		t.Fatalf("FileSet = %+v, want %+v", dl.FileSet, wantFileSet)
	}
	if !reflect.DeepEqual(dl.Files, files) {
		t.Fatalf("Files = %+v, want %+v", dl.Files, files)
	}

	// 同一秒的第二个清单卷追加 _2。
	vol2, err := WriteFileList(opts)
	if err != nil {
		t.Fatalf("第二次 WriteFileList: %v", err)
	}
	wantName2 := "list-task_" + ts.Local().Format("20060102_150405") + "_2.dlist.zip"
	if vol2.Name != wantName2 {
		t.Fatalf("同秒冲突文件名 = %q, want %q", vol2.Name, wantName2)
	}
}

func TestWriteFileListEmptyFiles(t *testing.T) {
	dir := t.TempDir()
	vol, err := WriteFileList(WriteFileListOptions{
		TargetDir: dir,
		TaskID:    "empty-list",
		Timestamp: time.Date(2026, 12, 8, 1, 2, 3, 0, time.Local),
		Blocksize: 1024,
		SourceOS:  "linux",
		Now:       testNow,
		FileSet:   FileSetInfo{IsFull: true},
	})
	if err != nil {
		t.Fatalf("WriteFileList: %v", err)
	}
	entries := readZipEntries(t, vol.Path)
	if got := string(entries[filelistName]); got != "[]" {
		t.Fatalf("空文件列表应编码为 [], 实际 %q", got)
	}

	dl, err := ReadFileList(vol.Path)
	if err != nil {
		t.Fatalf("ReadFileList: %v", err)
	}
	if dl.Files == nil {
		t.Fatal("读取空列表应返回非 nil 空切片")
	}
	if len(dl.Files) != 0 {
		t.Fatalf("Files 长度 = %d, want 0", len(dl.Files))
	}
}
