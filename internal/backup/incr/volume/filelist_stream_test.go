package volume

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// TestWriteFileListStreamMatchesMarshal 对拍流式写入的 filelist.json 与
// json.Marshal(records) 的字节序列，覆盖字段齐全/省略、转义、Unicode、
// 非法 UTF-8、空列表以及超过单次写入缓冲的大量记录。
func TestWriteFileListStreamMatchesMarshal(t *testing.T) {
	cases := []struct {
		name    string
		records []FileListRecord
	}{
		{name: "nil", records: nil},
		{name: "empty", records: []FileListRecord{}},
		{
			name: "fields",
			records: []FileListRecord{
				{
					Path:       "a<b>&c \"quote\" \\ back\nnewline\t\u2028line",
					Type:       "file",
					Size:       1 << 40,
					MtimeNS:    -123456789,
					Mode:       0o6755,
					Attrs:      0xffffffff,
					UID:        4294967295,
					GID:        65534,
					LinkTarget: "../目标 目录",
					BlockHash:  "AAA+/=-_BBB",
					BlockLists: []string{"h1", "h2", "h3"},
				},
				{
					Path: "bad\xff\xfe utf8",
					Type: "dir",
				},
			},
		},
		{
			name:    "many",
			records: manyFileListRecords(2000),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			vol, err := WriteFileList(WriteFileListOptions{
				TargetDir: dir,
				TaskID:    "stream-match",
				Timestamp: time.Date(2026, 12, 8, 1, 2, 3, 0, time.Local),
				Blocksize: 1024,
				SourceOS:  "linux",
				Now:       testNow,
				FileSet:   FileSetInfo{IsFull: true},
				Files:     tc.records,
			})
			if err != nil {
				t.Fatalf("WriteFileList: %v", err)
			}

			got := readZipEntries(t, vol.Path)[filelistName]
			// 写入口把 nil 归一成空切片，期望值也按同样的归一化编码。
			wantRecords := tc.records
			if wantRecords == nil {
				wantRecords = []FileListRecord{}
			}
			want, err := json.Marshal(wantRecords)
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("流式输出与 json.Marshal 不一致:\n got=%q\nwant=%q", got, want)
			}

			// 流式输出仍应是合法 JSON，并且能读回同一份记录。
			var decoded []FileListRecord
			if err := json.Unmarshal(got, &decoded); err != nil {
				t.Fatalf("解析流式输出失败: %v", err)
			}
			if len(decoded) != len(wantRecords) {
				t.Fatalf("记录数 = %d, want %d", len(decoded), len(wantRecords))
			}
		})
	}
}

// manyFileListRecords 生成超过 64KiB 的记录集，确保测试跨过 zip/deflate 的
// 内部缓冲边界，验证分条写入没有额外分隔或丢失。
func manyFileListRecords(n int) []FileListRecord {
	records := make([]FileListRecord, 0, n)
	for i := 0; i < n; i++ {
		records = append(records, FileListRecord{
			Path:    fmt.Sprintf("dir/nested/file-%06d.bin", i),
			Type:    "file",
			Size:    int64(i * 17),
			MtimeNS: int64(1765000000000000000 + i),
			Mode:    0o644,
			BlockLists: []string{
				fmt.Sprintf("list-%06d-a", i),
				fmt.Sprintf("list-%06d-b", i),
			},
		})
	}
	return records
}
