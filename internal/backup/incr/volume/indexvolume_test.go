package volume

import (
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"testing"
	"time"

	"autobackup/internal/backup/incr/core"
)

func TestWriteReadIndexVolume(t *testing.T) {
	dir := t.TempDir()
	fixed := testNow()

	blocks := []core.BlockRef{
		{Hash: core.HashBase64([]byte("alpha")), Size: 5},
		{Hash: core.HashBase64([]byte("beta-beta")), Size: 9},
	}
	list1 := []byte("0123456789abcdef0123456789abcdef")
	list2 := []byte("fedcba9876543210fedcba9876543210")
	listItems := map[string][]byte{
		core.HashBase64(list1): list1,
		core.HashBase64(list2): list2,
	}
	blockVolume := SealedVolume{
		Name: "task_b0123456789abcdef0123456789abcdef.dblock.zip",
		Path: Path(dir, "task_b0123456789abcdef0123456789abcdef.dblock.zip"),
		Size: 12345,
		Hash: core.HashBase64([]byte("whole dblock bytes")),
	}

	vol, err := WriteIndexVolume(WriteIndexOptions{
		TargetDir:   dir,
		TaskID:      "index-task",
		Blocksize:   1048576,
		SourceOS:    "linux",
		Now:         func() time.Time { return fixed },
		BlockVolume: blockVolume,
		Blocks:      blocks,
		ListItems:   listItems,
	})
	if err != nil {
		t.Fatalf("WriteIndexVolume: %v", err)
	}

	namePattern := regexp.MustCompile(`^index-task_i[0-9a-f]{32}\.dindex\.zip$`)
	if !namePattern.MatchString(vol.Name) {
		t.Fatalf("dindex 文件名 %q 不符合格式", vol.Name)
	}
	if vol.Hash != fileHash(t, vol.Path) {
		t.Fatal("索引卷整体哈希与文件不一致")
	}
	if got, want := filepath.Dir(vol.Path), filepath.Join(dir, DirIndexes); got != want {
		t.Fatalf("dindex 目录 = %q, want %q", got, want)
	}
	assertTempClean(t, dir)

	entries := readZipEntries(t, vol.Path)
	if len(entries) != 4 {
		t.Fatalf("索引卷条目数 = %d, want 4: %v", len(entries), entries)
	}

	wantManifest := `{"format":"autobackup/1","volume_type":"index","task_id":"index-task",` +
		`"source_os":"linux","created_at":"2026-12-08T03:04:05Z","blocksize":1048576,` +
		`"hash_algorithm":"SHA256","compression":"zip"}`
	if got := string(entries[manifestName]); got != wantManifest {
		t.Fatalf("manifest 内容不符:\n got %s\nwant %s", got, wantManifest)
	}

	volEntry := "vol/" + blockVolume.Name + ".json"
	wantVolEntry := fmt.Sprintf(
		`{"volume":"%s","volume_hash":"%s","volume_size":12345,"blocks":[`+
			`{"hash":"%s","size":5},{"hash":"%s","size":9}]}`,
		blockVolume.Name, blockVolume.Hash, blocks[0].Hash, blocks[1].Hash)
	if got := string(entries[volEntry]); got != wantVolEntry {
		t.Fatalf("vol 映射内容不符:\n got %s\nwant %s", got, wantVolEntry)
	}
	for hash, data := range listItems {
		got, ok := entries["list/"+hash]
		if !ok {
			t.Fatalf("缺少 list/%s 条目", hash)
		}
		if !reflect.DeepEqual(got, data) {
			t.Fatalf("list/%s 内容不符", hash)
		}
	}

	index, err := ReadIndexVolume(vol.Path)
	if err != nil {
		t.Fatalf("ReadIndexVolume: %v", err)
	}
	wantManifestStruct := newManifest(VolumeTypeIndex, "index-task", "linux", 1048576, fixed)
	if index.Manifest != wantManifestStruct {
		t.Fatalf("Manifest = %+v, want %+v", index.Manifest, wantManifestStruct)
	}
	wantVolume := IndexVolume{
		Volume:     blockVolume.Name,
		VolumeHash: blockVolume.Hash,
		VolumeSize: blockVolume.Size,
		Blocks:     blocks,
	}
	if !reflect.DeepEqual(index.Volume, wantVolume) {
		t.Fatalf("Volume = %+v, want %+v", index.Volume, wantVolume)
	}
	if !reflect.DeepEqual(index.Lists, listItems) {
		t.Fatalf("Lists = %v, want %v", index.Lists, listItems)
	}
}

func TestWriteIndexVolumeRejectsBadListHash(t *testing.T) {
	dir := t.TempDir()
	_, err := WriteIndexVolume(WriteIndexOptions{
		TargetDir: dir,
		TaskID:    "bad-list",
		Blocksize: 1024,
		SourceOS:  "windows",
		Now:       testNow,
		BlockVolume: SealedVolume{
			Name: "task_b0123456789abcdef0123456789abcdef.dblock.zip",
			Size: 10,
			Hash: core.HashBase64([]byte("volume")),
		},
		ListItems: map[string][]byte{"not-a-real-hash": []byte("content")},
	})
	requireErrorContains(t, err, "blocklist 块哈希不匹配")
}

func TestWriteIndexVolumeEmptyBlocksJSON(t *testing.T) {
	dir := t.TempDir()
	blockVolume := SealedVolume{
		Name: "task_b0123456789abcdef0123456789abcdef.dblock.zip",
		Size: 10,
		Hash: core.HashBase64([]byte("volume")),
	}
	vol, err := WriteIndexVolume(WriteIndexOptions{
		TargetDir:   dir,
		TaskID:      "empty-blocks",
		Blocksize:   1024,
		SourceOS:    "windows",
		Now:         testNow,
		BlockVolume: blockVolume,
	})
	if err != nil {
		t.Fatalf("WriteIndexVolume: %v", err)
	}
	entries := readZipEntries(t, vol.Path)
	want := fmt.Sprintf(`{"volume":"%s","volume_hash":"%s","volume_size":10,"blocks":[]}`,
		blockVolume.Name, blockVolume.Hash)
	if got := string(entries["vol/"+blockVolume.Name+".json"]); got != want {
		t.Fatalf("空 blocks 应编码为 []:\n got %s\nwant %s", got, want)
	}
}
