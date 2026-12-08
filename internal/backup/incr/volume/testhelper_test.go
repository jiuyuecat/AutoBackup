package volume

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testNow 是测试使用的固定时钟。
func testNow() time.Time {
	return time.Date(2026, 12, 8, 3, 4, 5, 0, time.UTC)
}

// requireErrorContains 断言错误非空且包含子串。
func requireErrorContains(t *testing.T, err error, substr string) {
	t.Helper()
	if err == nil {
		t.Fatalf("期望错误包含 %q，实际为 nil", substr)
	}
	if !strings.Contains(err.Error(), substr) {
		t.Fatalf("错误 %q 不包含 %q", err.Error(), substr)
	}
}

// readZipEntries 读取 zip 的全部条目内容，键为条目名。
func readZipEntries(t *testing.T, path string) map[string][]byte {
	t.Helper()
	zr, err := zip.OpenReader(path)
	if err != nil {
		t.Fatalf("打开测试 zip %s 失败: %v", path, err)
	}
	defer func() { _ = zr.Close() }()

	entries := make(map[string][]byte, len(zr.File))
	for _, file := range zr.File {
		reader, err := file.Open()
		if err != nil {
			t.Fatalf("打开条目 %s 失败: %v", file.Name, err)
		}
		data, err := io.ReadAll(reader)
		_ = reader.Close()
		if err != nil {
			t.Fatalf("读取条目 %s 失败: %v", file.Name, err)
		}
		entries[file.Name] = data
	}
	return entries
}

// writeTestZip 写一个测试 zip（用于构造损坏/手工卷）。
func writeTestZip(t *testing.T, path string, entries map[string][]byte) {
	t.Helper()
	file, err := os.Create(path)
	if err != nil {
		t.Fatalf("创建测试 zip 失败: %v", err)
	}
	zw := zip.NewWriter(file)
	for name, data := range entries {
		writer, err := zw.Create(name)
		if err != nil {
			t.Fatalf("创建条目 %s 失败: %v", name, err)
		}
		if _, err := writer.Write(data); err != nil {
			t.Fatalf("写入条目 %s 失败: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("关闭测试 zip 失败: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("关闭测试 zip 文件失败: %v", err)
	}
}

// fileHash 返回文件内容的 base64url(SHA256)。
func fileHash(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取文件 %s 失败: %v", path, err)
	}
	sum := sha256.Sum256(data)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// assertTempClean 断言临时目录为空（目录本身可以存在）。
func assertTempClean(t *testing.T, targetDir string) {
	t.Helper()
	tmpDir := filepath.Join(targetDir, ".tmp")
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatalf("读取临时目录失败: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("临时目录应清空，实际包含 %v", names)
	}
}

// marshalManifest 把结构化 manifest 编码，供手工构造 zip 使用。
func marshalManifest(t *testing.T, manifest Manifest) []byte {
	t.Helper()
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("编码 manifest 失败: %v", err)
	}
	return data
}

// decodeManifest 解析 manifest.json。
func decodeManifest(data []byte) (Manifest, error) {
	var manifest Manifest
	err := json.Unmarshal(data, &manifest)
	return manifest, err
}
