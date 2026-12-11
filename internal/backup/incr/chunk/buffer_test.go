package chunk

import (
	"runtime/debug"
	"testing"
)

func TestChunkerReadBufferSize(t *testing.T) {
	c, err := NewChunker(1024)
	if err != nil {
		t.Fatalf("NewChunker: %v", err)
	}

	// 关闭 GC，避免 sync.Pool 在测试过程中被清空导致假失败。
	oldGC := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(oldGC)

	first := c.getBuf()
	if len(first) != 1024 {
		t.Fatalf("缓冲长度 = %d，期望 1024", len(first))
	}
	c.putBuf(first)
}
