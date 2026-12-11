package restorecommon

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestIsConflict(t *testing.T) {
	tests := []struct {
		name   string
		policy string
		want   bool
	}{
		{"overwrite", ConflictOverwrite, true},
		{"skip", ConflictSkip, true},
		{"rename", ConflictRename, true},
		{"空串不合法", "", false},
		{"大小写敏感", "Overwrite", false},
		{"未知值", "unknown", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsConflict(tt.policy); got != tt.want {
				t.Fatalf("IsConflict(%q) = %v, want %v", tt.policy, got, tt.want)
			}
		})
	}
}

func TestNormalizeConflict(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		{"空串归一化为覆盖", "", ConflictOverwrite},
		{"覆盖保持", ConflictOverwrite, ConflictOverwrite},
		{"跳过保持", ConflictSkip, ConflictSkip},
		{"重命名保持", ConflictRename, ConflictRename},
		{"非法值原样返回", "unknown", "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NormalizeConflict(tt.value); got != tt.want {
				t.Fatalf("NormalizeConflict(%q) = %q, want %q", tt.value, got, tt.want)
			}
		})
	}
}

func TestCreateTemp(t *testing.T) {
	dir := t.TempDir()
	f, err := CreateTemp(dir)
	if err != nil {
		t.Fatalf("CreateTemp() error = %v", err)
	}
	defer f.Close()

	name := filepath.Base(f.Name())
	if !strings.HasPrefix(name, ".autobackup-restore-") || !strings.HasSuffix(name, ".tmp") {
		t.Fatalf("临时文件名 %q 不符合模式 %q", name, TempPattern)
	}
	if got := filepath.Dir(f.Name()); got != dir {
		t.Fatalf("临时文件目录 = %q, want %q", got, dir)
	}
	if _, err := f.WriteString("probe"); err != nil {
		t.Fatalf("临时文件不可写: %v", err)
	}
	if _, err := os.Stat(f.Name()); err != nil {
		t.Fatalf("临时文件未落盘: %v", err)
	}
}

func TestResolveTarget(t *testing.T) {
	tests := []struct {
		name       string
		policy     string
		wantSkip   bool
		wantInfo   bool
		wantFinalB bool // true 表示期望 final == dest
	}{
		{"不存在-默认覆盖", ConflictOverwrite, false, false, true},
		{"不存在-跳过策略不生效", ConflictSkip, false, false, true},
		{"存在-覆盖", ConflictOverwrite, false, true, true},
		{"存在-空策略按覆盖", "", false, true, true},
		{"存在-跳过", ConflictSkip, true, true, false},
		{"存在-重命名", ConflictRename, false, true, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			dest := filepath.Join(dir, "target.txt")
			if tt.wantInfo {
				if err := os.WriteFile(dest, []byte("old"), 0o644); err != nil {
					t.Fatalf("准备目标失败: %v", err)
				}
			}

			final, skip, info, err := ResolveTarget(dest, tt.policy)
			if err != nil {
				t.Fatalf("ResolveTarget() error = %v", err)
			}
			if skip != tt.wantSkip {
				t.Fatalf("skip = %v, want %v", skip, tt.wantSkip)
			}
			if (info != nil) != tt.wantInfo {
				t.Fatalf("info 非空 = %v, want %v", (info != nil), tt.wantInfo)
			}
			if tt.wantFinalB {
				if final != dest {
					t.Fatalf("final = %q, want dest %q", final, dest)
				}
				return
			}
			if tt.wantSkip {
				if final != "" {
					t.Fatalf("skip 时 final = %q, want 空串", final)
				}
				return
			}
			// 重命名策略：返回可解析且尚未占用的候选名，扩展名保留。
			if final == "" || final == dest {
				t.Fatalf("重命名 final = %q, 应为新候选名", final)
			}
			if filepath.Ext(final) != filepath.Ext(dest) {
				t.Fatalf("候选名 %q 丢失扩展名", final)
			}
			if _, err := os.Lstat(final); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("候选名 %q 未被占用 (err=%v)", final, err)
			}
		})
	}
}

func TestResolveTargetStatError(t *testing.T) {
	// 含 NUL 的路径 Lstat 返回非 NotExist 错误，应原样返回。
	final, skip, info, err := ResolveTarget("bad\x00path", ConflictOverwrite)
	if err == nil {
		t.Fatal("期望 Lstat 错误，得到 nil")
	}
	if final != "" || skip || info != nil {
		t.Fatalf("错误路径返回值 final=%q skip=%v info=%v，应为空/false/nil", final, skip, info)
	}
}

func TestUniqueName(t *testing.T) {
	tests := []struct {
		name string
		base string // 已存在的原始名
		want string // 期望候选文件名（不含 dir）
	}{
		{"普通扩展名", "report.txt", "report_1.txt"},
		{"多扩展名保留末段", "a.b.c", "a.b_1.c"},
		{"无扩展名", "README", "README_1"},
		{"点文件整体作基名", ".env", ".env_1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, tt.base), []byte("x"), 0o644); err != nil {
				t.Fatalf("准备文件失败: %v", err)
			}
			got, err := UniqueName(dir, tt.base)
			if err != nil {
				t.Fatalf("UniqueName() error = %v", err)
			}
			want := filepath.Join(dir, tt.want)
			if got != want {
				t.Fatalf("UniqueName() = %q, want %q", got, want)
			}
			if _, err := os.Lstat(got); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("候选 %q 应未被占用 (err=%v)", got, err)
			}
		})
	}
}

func TestUniqueNameIncrements(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"f.txt", "f_1.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatalf("准备文件 %s 失败: %v", name, err)
		}
	}
	got, err := UniqueName(dir, "f.txt")
	if err != nil {
		t.Fatalf("UniqueName() error = %v", err)
	}
	if want := filepath.Join(dir, "f_2.txt"); got != want {
		t.Fatalf("UniqueName() = %q, want %q", got, want)
	}
}

func TestUniqueNameCheckError(t *testing.T) {
	// 候选路径 Lstat 出错（NUL 路径）应返回可识别的 *RenameError。
	_, err := UniqueName("bad\x00dir", "f.txt")
	if err == nil {
		t.Fatal("期望错误，得到 nil")
	}
	var re *RenameError
	if !errors.As(err, &re) {
		t.Fatalf("错误类型 = %T, want *RenameError", err)
	}
	if re.Exhausted {
		t.Fatal("检查失败不应标记为 Exhausted")
	}
	if re.Candidate == "" || re.Err == nil {
		t.Fatalf("RenameError 缺少 Candidate/Err: %+v", re)
	}
	if !errors.Is(err, re.Err) {
		t.Fatal("Unwrap 未暴露底层错误")
	}
	if !strings.Contains(re.Error(), "检查重命名目标") {
		t.Fatalf("Error() 文案异常: %q", re.Error())
	}
}

func TestRenameInto(t *testing.T) {
	tests := []struct {
		name      string
		overwrite bool
		preExist  bool
	}{
		{"覆盖-目标不存在", true, false},
		{"非覆盖-目标不存在", false, false},
		{"覆盖-目标已存在", true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			tmp := filepath.Join(dir, "src.tmp")
			dest := filepath.Join(dir, "dest.txt")
			if err := os.WriteFile(tmp, []byte("new"), 0o644); err != nil {
				t.Fatalf("准备临时文件失败: %v", err)
			}
			if tt.preExist {
				if err := os.WriteFile(dest, []byte("old"), 0o644); err != nil {
					t.Fatalf("准备目标失败: %v", err)
				}
			}

			if err := RenameInto(tmp, dest, tt.overwrite); err != nil {
				t.Fatalf("RenameInto() error = %v", err)
			}
			data, err := os.ReadFile(dest)
			if err != nil {
				t.Fatalf("读取目标失败: %v", err)
			}
			if string(data) != "new" {
				t.Fatalf("目标内容 = %q, want %q", data, "new")
			}
			if _, err := os.Lstat(tmp); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("临时文件应已不存在 (err=%v)", err)
			}
		})
	}
}

func TestRenameIntoSourceMissing(t *testing.T) {
	dir := t.TempDir()
	err := RenameInto(filepath.Join(dir, "missing.tmp"), filepath.Join(dir, "dest.txt"), true)
	if err == nil {
		t.Fatal("源不存在时期望改名错误，得到 nil")
	}
}

func TestRenameIntoWindowsReadOnly(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("只读属性覆盖仅 Windows 平台有意义")
	}
	dir := t.TempDir()
	tmp := filepath.Join(dir, "src.tmp")
	dest := filepath.Join(dir, "dest.txt")
	if err := os.WriteFile(tmp, []byte("new"), 0o644); err != nil {
		t.Fatalf("准备临时文件失败: %v", err)
	}
	if err := os.WriteFile(dest, []byte("old"), 0o444); err != nil {
		t.Fatalf("准备只读目标失败: %v", err)
	}

	if err := RenameInto(tmp, dest, true); err != nil {
		t.Fatalf("覆盖只读文件失败: %v", err)
	}
	data, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("读取目标失败: %v", err)
	}
	if string(data) != "new" {
		t.Fatalf("目标内容 = %q, want %q", data, "new")
	}
}

// cancelAfterFirstReader 在第一次读取后取消 ctx，用于模拟复制中途取消。
type cancelAfterFirstReader struct {
	cancel context.CancelFunc
	data   []byte
	sent   bool
}

func (r *cancelAfterFirstReader) Read(p []byte) (int, error) {
	if r.sent {
		return 0, io.EOF
	}
	r.sent = true
	n := copy(p, r.data)
	r.cancel()
	return n, nil
}

func TestContextReader(t *testing.T) {
	t.Run("正常读取", func(t *testing.T) {
		ctx := context.Background()
		r := NewContextReader(ctx, strings.NewReader("hello world"))
		got, err := io.ReadAll(r)
		if err != nil {
			t.Fatalf("ReadAll() error = %v", err)
		}
		if !bytes.Equal(got, []byte("hello world")) {
			t.Fatalf("读取内容 = %q", got)
		}
	})

	t.Run("已取消的上下文", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		r := NewContextReader(ctx, strings.NewReader("data"))
		buf := make([]byte, 4)
		n, err := r.Read(buf)
		if n != 0 || !errors.Is(err, context.Canceled) {
			t.Fatalf("Read() = (%d, %v), want (0, context.Canceled)", n, err)
		}
	})

	t.Run("读取中途取消", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := NewContextReader(ctx, &cancelAfterFirstReader{
			cancel: cancel,
			data:   []byte("payload"),
		})
		_, err := io.Copy(io.Discard, r)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("io.Copy() error = %v, want context.Canceled", err)
		}
	})
}
