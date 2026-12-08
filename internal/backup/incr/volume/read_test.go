package volume

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"autobackup/internal/backup/incr/core"
)

func TestReadBlock(t *testing.T) {
	dir := t.TempDir()
	w, err := NewBlockWriter(BlockWriterOptions{
		TargetDir:  dir,
		TaskID:     "read-block",
		Blocksize:  8,
		DblockSize: 1024,
		SourceOS:   "windows",
		Now:        testNow,
	})
	if err != nil {
		t.Fatalf("NewBlockWriter: %v", err)
	}
	alpha := []byte("abcdefgh")
	beta := []byte("ijkl")
	if err := w.Add(core.HashBase64(alpha), alpha); err != nil {
		t.Fatalf("Add alpha: %v", err)
	}
	if err := w.Add(core.HashBase64(beta), beta); err != nil {
		t.Fatalf("Add beta: %v", err)
	}
	vol, err := w.Seal()
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}

	got, err := ReadBlock(vol.Path, core.HashBase64(alpha))
	if err != nil {
		t.Fatalf("ReadBlock: %v", err)
	}
	if string(got) != string(alpha) {
		t.Fatalf("ReadBlock = %q, want %q", got, alpha)
	}

	_, err = ReadBlock(vol.Path, core.HashBase64([]byte("missing")))
	requireErrorContains(t, err, "缺少块")

	_, err = ReadBlock(vol.Path, "")
	requireErrorContains(t, err, "不能为空")

	// 条目名正确但内容与名称哈希不一致。
	mismatchPath := filepath.Join(dir, "mismatch.dblock.zip")
	writeTestZip(t, mismatchPath, map[string][]byte{
		core.HashBase64(alpha): []byte("different"),
	})
	_, err = ReadBlock(mismatchPath, core.HashBase64(alpha))
	requireErrorContains(t, err, "校验失败")

	// 不是 zip。
	notZip := filepath.Join(dir, "not-a-zip.dblock.zip")
	if err := os.WriteFile(notZip, []byte("this is not a zip"), 0o644); err != nil {
		t.Fatalf("写测试文件失败: %v", err)
	}
	_, err = ReadBlock(notZip, core.HashBase64(alpha))
	requireErrorContains(t, err, "打开数据卷失败")
}

func TestReadCorruptVolumes(t *testing.T) {
	dir := t.TempDir()

	// 格式版本不符。
	badFormat := newManifest(VolumeTypeFiles, "task", "windows", 1024, testNow())
	badFormat.Format = "autobackup/999"
	badFormatPath := filepath.Join(dir, "bad-format.dlist.zip")
	writeTestZip(t, badFormatPath, map[string][]byte{
		manifestName: marshalManifest(t, badFormat),
		filesetName:  []byte("{}"),
		filelistName: []byte("[]"),
	})
	_, err := ReadFileList(badFormatPath)
	requireErrorContains(t, err, "格式")

	// 卷类型不符。
	wrongType := newManifest(VolumeTypeBlocks, "task", "windows", 1024, testNow())
	wrongTypePath := filepath.Join(dir, "wrong-type.dlist.zip")
	writeTestZip(t, wrongTypePath, map[string][]byte{
		manifestName: marshalManifest(t, wrongType),
		filesetName:  []byte("{}"),
		filelistName: []byte("[]"),
	})
	_, err = ReadFileList(wrongTypePath)
	requireErrorContains(t, err, "类型")

	// 缺少 manifest。
	noManifestPath := filepath.Join(dir, "no-manifest.dlist.zip")
	writeTestZip(t, noManifestPath, map[string][]byte{
		filesetName:  []byte("{}"),
		filelistName: []byte("[]"),
	})
	_, err = ReadFileList(noManifestPath)
	requireErrorContains(t, err, "缺少 manifest.json")

	// fileset.json 无法解析。
	badJSONManifest := newManifest(VolumeTypeFiles, "task", "windows", 1024, testNow())
	badJSONPath := filepath.Join(dir, "bad-json.dlist.zip")
	writeTestZip(t, badJSONPath, map[string][]byte{
		manifestName: marshalManifest(t, badJSONManifest),
		filesetName:  []byte(`{"timestamp":`),
		filelistName: []byte("[]"),
	})
	_, err = ReadFileList(badJSONPath)
	requireErrorContains(t, err, "解析")

	// 截断的 zip。
	validPath := filepath.Join(dir, "valid.dlist.zip")
	validManifest := newManifest(VolumeTypeFiles, "task", "windows", 1024, testNow())
	writeTestZip(t, validPath, map[string][]byte{
		manifestName: marshalManifest(t, validManifest),
		filesetName:  []byte(`{"timestamp":"2026-12-08T03:04:05Z","is_full":true,"file_count":1,"total_size":1}`),
		filelistName: []byte("[]"),
	})
	data, err := os.ReadFile(validPath)
	if err != nil {
		t.Fatalf("读取有效卷失败: %v", err)
	}
	truncatedPath := filepath.Join(dir, "truncated.dlist.zip")
	if err := os.WriteFile(truncatedPath, data[:len(data)/2], 0o644); err != nil {
		t.Fatalf("写截断卷失败: %v", err)
	}
	_, err = ReadFileList(truncatedPath)
	requireErrorContains(t, err, "打开清单卷失败")

	// 索引卷：缺少 vol/ 映射。
	indexManifest := newManifest(VolumeTypeIndex, "task", "linux", 1024, testNow())
	listContent := []byte("blocklist bytes")
	noVolPath := filepath.Join(dir, "no-vol.dindex.zip")
	writeTestZip(t, noVolPath, map[string][]byte{
		manifestName:                           marshalManifest(t, indexManifest),
		"list/" + core.HashBase64(listContent): listContent,
	})
	_, err = ReadIndexVolume(noVolPath)
	requireErrorContains(t, err, "缺少 vol/")

	// 索引卷：未知条目。
	validVol := IndexVolume{
		Volume:     "task_b0123456789abcdef0123456789abcdef.dblock.zip",
		VolumeHash: core.HashBase64([]byte("volume")),
		VolumeSize: 10,
		Blocks:     []core.BlockRef{},
	}
	volJSON, err := json.Marshal(validVol)
	if err != nil {
		t.Fatalf("编码 IndexVolume 失败: %v", err)
	}
	unknownPath := filepath.Join(dir, "unknown.dindex.zip")
	writeTestZip(t, unknownPath, map[string][]byte{
		manifestName:                       marshalManifest(t, indexManifest),
		"vol/" + validVol.Volume + ".json": volJSON,
		"extra.txt":                        []byte("extra"),
	})
	_, err = ReadIndexVolume(unknownPath)
	requireErrorContains(t, err, "未知条目")

	// 索引卷：list 内容与条目名哈希不符。
	badListPath := filepath.Join(dir, "bad-list.dindex.zip")
	writeTestZip(t, badListPath, map[string][]byte{
		manifestName:                           marshalManifest(t, indexManifest),
		"vol/" + validVol.Volume + ".json":     volJSON,
		"list/" + core.HashBase64([]byte("x")): []byte("y"),
	})
	_, err = ReadIndexVolume(badListPath)
	requireErrorContains(t, err, "校验失败")
}

func TestReadIndexVolumeWrongType(t *testing.T) {
	dir := t.TempDir()
	manifest := newManifest(VolumeTypeFiles, "task", "windows", 1024, time.Now())
	path := filepath.Join(dir, "wrong-type.dindex.zip")
	writeTestZip(t, path, map[string][]byte{
		manifestName: marshalManifest(t, manifest),
	})
	_, err := ReadIndexVolume(path)
	requireErrorContains(t, err, "类型")
}
