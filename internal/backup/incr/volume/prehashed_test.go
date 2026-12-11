package volume

import (
	"testing"
	"time"

	"autobackup/internal/backup/incr/core"
)

func TestBlockWriterAddPrehashedSkipsVerificationButKeepsChecks(t *testing.T) {
	dir := t.TempDir()
	fixed := testNow()
	w, err := NewBlockWriter(BlockWriterOptions{
		TargetDir:  dir,
		TaskID:     "task",
		Blocksize:  4,
		DblockSize: 1024,
		SourceOS:   "windows",
		Now:        func() time.Time { return fixed },
	})
	if err != nil {
		t.Fatalf("NewBlockWriter: %v", err)
	}
	defer func() { _ = w.Abort() }()

	data := []byte("abcd")
	hash := core.HashBase64(data)
	if err := w.AddPrehashed(hash, data); err != nil {
		t.Fatalf("AddPrehashed: %v", err)
	}
	if err := w.AddPrehashed(hash, data); err == nil {
		t.Fatal("同一卷重复写入相同块应报错")
	}
	if err := w.AddPrehashed("", data); err == nil {
		t.Fatal("空块哈希应报错")
	}
	if err := w.AddPrehashed("empty", nil); err == nil {
		t.Fatal("空块应报错")
	}
	if err := w.AddPrehashed("large", make([]byte, 5)); err == nil {
		t.Fatal("超过 blocksize 的块应报错")
	}

	vol, err := w.Seal()
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	entries := readZipEntries(t, vol.Path)
	if got := string(entries[hash]); got != string(data) {
		t.Fatalf("dblock 条目 %s = %q，期望 %q", hash, got, data)
	}
}
