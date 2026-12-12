package index

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestOpenReadonlyMissingFile 验证只读打开不会创建空库：文件不存在时返回
// fs.ErrNotExist，且路径上不出现新文件。
func TestOpenReadonlyMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.db")
	_, err := OpenReadonly(path)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("只读打开不存在的库错误 = %v，期望 fs.ErrNotExist", err)
	}
	if _, statErr := os.Stat(path); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("只读打开不得创建库文件，stat 错误 = %v", statErr)
	}
}

// TestOpenReadonlyRejectsWrites 验证只读连接池拒绝写入（query_only 由 SQLite
// 强制），读方法正常可用。
func TestOpenReadonlyRejectsWrites(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "index.db")

	writer, err := Open(path)
	if err != nil {
		t.Fatalf("打开写库失败: %v", err)
	}
	defer func() { _ = writer.Close() }()

	ctx := context.Background()
	vol := insertTestVolume(t, writer, "dblock-ro.zip", "blocks")
	block := insertTestBlock(t, writer, "hash-ro", 8, vol.ID)

	reader, err := OpenReadonly(path)
	if err != nil {
		t.Fatalf("只读打开失败: %v", err)
	}
	defer func() { _ = reader.Close() }()

	got, err := reader.GetBlock(ctx, block.ID)
	if err != nil {
		t.Fatalf("只读连接读取块失败: %v", err)
	}
	if got.Hash != "hash-ro" || got.VolumeID != vol.ID {
		t.Fatalf("只读读取的块 = %+v", got)
	}
	if err := reader.InsertBlock(ctx, &Block{Hash: "should-fail", Size: 1, VolumeID: vol.ID}); err == nil {
		t.Fatal("只读连接写入应失败")
	} else if !strings.Contains(err.Error(), "readonly") {
		t.Fatalf("只读连接写入错误未包含 readonly: %v", err)
	}

	// 只读连接上可以开事务做跨语句一致读，但事务内写入同样被拒绝。
	tx, err := reader.Begin(ctx)
	if err != nil {
		t.Fatalf("只读连接开始事务失败: %v", err)
	}
	if _, err := tx.GetBlock(ctx, block.ID); err != nil {
		t.Fatalf("只读事务内读取块失败: %v", err)
	}
	if err := tx.InsertBlock(ctx, &Block{Hash: "tx-fail", Size: 1, VolumeID: vol.ID}); err == nil {
		t.Fatal("只读事务内写入应失败")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("只读事务回滚失败: %v", err)
	}
}

// TestOpenReadonlyConcurrentReadsDuringWrite 验证只读连接池能并发读，且不与
// 写事务互斥：WAL 下写连接持有一个未提交事务时，只读连接仍能读取已提交的
// 快照，不会阻塞。
func TestOpenReadonlyConcurrentReadsDuringWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "index.db")

	writer, err := Open(path)
	if err != nil {
		t.Fatalf("打开写库失败: %v", err)
	}
	defer func() { _ = writer.Close() }()

	ctx := context.Background()
	vol := insertTestVolume(t, writer, "dblock-conc.zip", "blocks")
	const committed = 32
	for i := 0; i < committed; i++ {
		insertTestBlock(t, writer, fmt.Sprintf("hash-%02d", i), int64(i+1), vol.ID)
	}

	reader, err := OpenReadonly(path)
	if err != nil {
		t.Fatalf("只读打开失败: %v", err)
	}
	defer func() { _ = reader.Close() }()

	// 写连接持有一个未提交事务：写入一个新块但不提交。
	tx, err := writer.Begin(ctx)
	if err != nil {
		t.Fatalf("开始写事务失败: %v", err)
	}
	uncommitted := &Block{Hash: "uncommitted", Size: 1, VolumeID: vol.ID}
	if err := tx.InsertBlock(ctx, uncommitted); err != nil {
		t.Fatalf("事务内写入块失败: %v", err)
	}

	// 只读连接在同一时刻并发读取：应看到已提交的 32 个块，且不被写事务阻塞。
	const goroutines = 8
	var wg sync.WaitGroup
	errs := make(chan error, goroutines)
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var n int
			if err := reader.StreamAllBlocks(ctx, func(*Block) error {
				n++
				return nil
			}); err != nil {
				errs <- err
				return
			}
			if n != committed {
				errs <- fmt.Errorf("并发读看到 %d 个块，期望已提交的 %d 个", n, committed)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("并发只读失败: %v", err)
	}

	if err := tx.Commit(); err != nil {
		t.Fatalf("提交写事务失败: %v", err)
	}

	// 提交后只读连接能看到新块。
	var total int
	if err := reader.StreamAllBlocks(ctx, func(*Block) error {
		total++
		return nil
	}); err != nil {
		t.Fatalf("提交后只读遍历失败: %v", err)
	}
	if total != committed+1 {
		t.Fatalf("提交后只读看到 %d 个块，期望 %d", total, committed+1)
	}
}
