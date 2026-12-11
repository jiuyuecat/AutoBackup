//go:build !race

package chunk

import (
	"runtime/debug"
	"testing"
)

// race 模式下 Go 故意让 sync.Pool 不复用对象（避免掩盖竞态），
// 因此“同一块内存”的断言只在非 race 模式有意义。
func TestChunkerReusesReadBuffer(t *testing.T) {
	c, err := NewChunker(1024)
	if err != nil {
		t.Fatalf("NewChunker: %v", err)
	}

	oldGC := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(oldGC)

	first := c.getBuf()
	c.putBuf(first)
	second := c.getBuf()
	defer c.putBuf(second)
	if &first[0] != &second[0] {
		t.Fatal("第二次取缓冲没有复用池中的同一块内存")
	}
}
