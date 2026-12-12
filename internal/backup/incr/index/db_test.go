package index

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// openTestDB 在临时目录打开一个索引库，并在测试结束时关闭。
func openTestDB(t *testing.T) *DB {
	t.Helper()
	d, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("打开测试索引库失败: %v", err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Errorf("关闭测试索引库失败: %v", err)
		}
	})
	return d
}

func TestOpenCreatesParentDirectoryAndSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "deeper", "index.db")
	d, err := Open(path)
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	defer func() { _ = d.Close() }()

	if _, err := os.Stat(path); err != nil {
		t.Fatalf("索引库文件未创建: %v", err)
	}

	ctx := context.Background()
	var version int
	if err := d.db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatalf("读取 schema_migrations 失败: %v", err)
	}
	if version != 1 {
		t.Fatalf("迁移版本 = %d，期望 1", version)
	}

	wantTables := []string{
		"schema_migrations", "config", "remotevolume", "fileset", "filelookup",
		"filesetentry", "blockset", "block", "blocksetentry", "blocklisthash",
		"deletedblock", "indexblocklink",
	}
	rows, err := d.db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		t.Fatalf("查询表列表失败: %v", err)
	}
	got := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			t.Fatalf("读取表名失败: %v", err)
		}
		got[name] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		t.Fatalf("读取表名失败: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("关闭表名查询失败: %v", err)
	}
	for _, name := range wantTables {
		if !got[name] {
			t.Errorf("缺少表 %q", name)
		}
	}

	var indexName string
	if err := d.db.QueryRowContext(ctx,
		`SELECT name FROM sqlite_master WHERE type = 'index' AND name = 'ux_filelookup'`,
	).Scan(&indexName); err != nil {
		t.Fatalf("缺少唯一索引 ux_filelookup: %v", err)
	}
}

func TestOpenIsIdempotentAndKeepsConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	ctx := context.Background()

	d1, err := Open(path)
	if err != nil {
		t.Fatalf("第一次打开索引库失败: %v", err)
	}
	if err := d1.SetConfig(ctx, "blocksize", "1048576"); err != nil {
		t.Fatalf("写入配置失败: %v", err)
	}
	if err := d1.Close(); err != nil {
		t.Fatalf("关闭索引库失败: %v", err)
	}

	d2, err := Open(path)
	if err != nil {
		t.Fatalf("第二次打开索引库失败: %v", err)
	}
	defer func() { _ = d2.Close() }()

	values, err := d2.GetConfigMap(ctx)
	if err != nil {
		t.Fatalf("重新打开后读取配置失败: %v", err)
	}
	if values["blocksize"] != "1048576" {
		t.Fatalf("blocksize = %q，期望 %q", values["blocksize"], "1048576")
	}

	var count int
	if err := d2.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&count); err != nil {
		t.Fatalf("统计迁移记录失败: %v", err)
	}
	if count != 1 {
		t.Fatalf("迁移记录数 = %d，期望 1（重复打开不得重复应用迁移）", count)
	}
}

func TestOpenRejectsEmptyPath(t *testing.T) {
	if _, err := Open("   "); err == nil {
		t.Fatal("空路径应返回错误")
	} else if !strings.Contains(err.Error(), "路径不能为空") {
		t.Fatalf("错误信息缺少中文上下文: %v", err)
	}
}

func TestConnectionPragmas(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	var journalMode string
	if err := d.db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journalMode); err != nil {
		t.Fatalf("读取 journal_mode 失败: %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Fatalf("journal_mode = %q，期望 wal", journalMode)
	}

	var foreignKeys int
	if err := d.db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil {
		t.Fatalf("读取 foreign_keys 失败: %v", err)
	}
	if foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d，期望 1", foreignKeys)
	}

	var busyTimeout int
	if err := d.db.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busyTimeout); err != nil {
		t.Fatalf("读取 busy_timeout 失败: %v", err)
	}
	if busyTimeout != 5000 {
		t.Fatalf("busy_timeout = %d，期望 5000", busyTimeout)
	}
}

func TestForeignKeysAreEnforced(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	if err := d.InsertFileSet(ctx, &FileSet{
		VolumeID: 999, Timestamp: "2026-12-08T00:00:00Z", IsFull: true,
	}); err == nil {
		t.Fatal("fileset 引用不存在的卷应失败")
	}

	if err := d.InsertBlock(ctx, &Block{Hash: "h", Size: 1, VolumeID: 999}); err == nil {
		t.Fatal("block 引用不存在的卷应失败")
	}

	volume := insertTestVolume(t, d, "files-1.zip", "files")
	fs := insertTestFileSet(t, d, volume.ID, "2026-12-08T00:00:00Z")
	if err := d.InsertFileSetEntry(ctx, fs.ID, 999); err == nil {
		t.Fatal("filesetentry 引用不存在的文件应失败")
	}
}

func TestTransactionRollbackAndCommit(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	tx, err := d.Begin(ctx)
	if err != nil {
		t.Fatalf("开始事务失败: %v", err)
	}
	if err := tx.SetConfig(ctx, "rolled_back", "1"); err != nil {
		t.Fatalf("事务内写入失败: %v", err)
	}
	volume := &RemoteVolume{
		Name: "temp.zip", Type: "blocks", State: "temporary", CreatedAt: "2026-12-08T00:00:00Z",
	}
	if err := tx.InsertVolume(ctx, volume); err != nil {
		t.Fatalf("事务内插入卷失败: %v", err)
	}
	if volume.ID == 0 {
		t.Fatal("事务内插入卷未回填 ID")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("回滚事务失败: %v", err)
	}

	values, err := d.GetConfigMap(ctx)
	if err != nil {
		t.Fatalf("回滚后读取配置失败: %v", err)
	}
	if _, ok := values["rolled_back"]; ok {
		t.Fatal("回滚后配置仍存在")
	}
	if _, err := d.GetVolume(ctx, volume.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("回滚后卷仍存在，错误 = %v", err)
	}

	tx, err = d.Begin(ctx)
	if err != nil {
		t.Fatalf("开始第二个事务失败: %v", err)
	}
	if err := tx.SetConfig(ctx, "committed", "yes"); err != nil {
		t.Fatalf("事务内写入失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("提交事务失败: %v", err)
	}
	values, err = d.GetConfigMap(ctx)
	if err != nil {
		t.Fatalf("提交后读取配置失败: %v", err)
	}
	if values["committed"] != "yes" {
		t.Fatalf("配置值 = %q，期望 yes", values["committed"])
	}

	if err := tx.Rollback(); err == nil {
		t.Fatal("已提交的事务再次回滚应返回错误")
	}
}

func TestAPIMethodsOnDBAndTx(t *testing.T) {
	required := []string{
		"SetConfig", "GetConfigMap",
		"InsertVolume", "GetVolume", "GetVolumeByName", "ListVolumes",
		"UpdateVolumeState", "DeleteVolume",
		"InsertFileSet", "GetFileSet", "LatestFileSet", "ListFileSets", "DeleteFileSet",
		"InsertFileLookup", "FindFileLookup", "ListFileLookupsByFileSet",
		"DeleteOrphanFileLookups",
		"InsertFileSetEntry", "DeleteFileSetEntries",
		"InsertBlockSet", "FindBlockSet", "GetBlockSet", "GetBlockSetContents",
		"InsertBlockSetEntry", "ListBlockSetEntries",
		"InsertBlock", "FindBlock", "GetBlock", "ListBlocksByVolume",
		"UpdateBlockVolume", "UpdateBlockVolumes", "DeleteBlock", "DeleteBlocksByIDs", "ListUnreferencedBlocks",
		"ListBlockVolumeNamesByFileSet",
		"InsertBlockListHash", "ListBlockListHashes",
		"InsertDeletedBlockIgnore", "InsertIndexBlockLink", "ListIndexBlockLinks",
		"SaveVerifyPlan", "GetVerifyPlan", "DeleteVerifyPlan",
	}
	for _, target := range []struct {
		name string
		typ  reflect.Type
	}{
		{"*DB", reflect.TypeOf((*DB)(nil))},
		{"*Tx", reflect.TypeOf((*Tx)(nil))},
	} {
		for _, method := range required {
			if _, ok := target.typ.MethodByName(method); !ok {
				t.Errorf("%s 缺少契约方法 %s", target.name, method)
			}
		}
	}
}

// ---------------------------------- helpers ---------------------------------

func insertTestVolume(t *testing.T, d *DB, name, typ string) *RemoteVolume {
	t.Helper()
	v := &RemoteVolume{
		Name:      name,
		Type:      typ,
		Hash:      "hash-" + name,
		State:     "uploaded",
		CreatedAt: "2026-12-08T00:00:00Z",
		Size:      1024,
	}
	if err := d.InsertVolume(context.Background(), v); err != nil {
		t.Fatalf("插入测试卷 %q 失败: %v", name, err)
	}
	return v
}

func insertTestFileSet(t *testing.T, d *DB, volumeID int64, timestamp string) *FileSet {
	t.Helper()
	fs := &FileSet{
		VolumeID:  volumeID,
		Timestamp: timestamp,
		FileCount: 1,
		TotalSize: 10,
		IsFull:    true,
		SourceOS:  "windows",
	}
	if err := d.InsertFileSet(context.Background(), fs); err != nil {
		t.Fatalf("插入测试版本失败: %v", err)
	}
	return fs
}

func insertTestFile(t *testing.T, d *DB, path, typ string, blocksetID int64, metaHash string) *FileLookup {
	t.Helper()
	f := &FileLookup{
		Path:       path,
		Type:       typ,
		Size:       10,
		MtimeNS:    1765000000123000000,
		MetaHash:   metaHash,
		MetaJSON:   `{"type":"` + typ + `"}`,
		BlocksetID: blocksetID,
	}
	if err := d.InsertFileLookup(context.Background(), f); err != nil {
		t.Fatalf("插入测试文件记录 %q 失败: %v", path, err)
	}
	return f
}

func insertTestBlock(t *testing.T, d *DB, hash string, size, volumeID int64) *Block {
	t.Helper()
	b := &Block{Hash: hash, Size: size, VolumeID: volumeID}
	if err := d.InsertBlock(context.Background(), b); err != nil {
		t.Fatalf("插入测试块 %q 失败: %v", hash, err)
	}
	return b
}

// testCountRows 执行 COUNT/标量查询，供已删除 DAO 的替代断言使用。
func testCountRows(t *testing.T, d *DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := d.db.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("执行测试查询失败: %v", err)
	}
	return n
}
