package volume

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"
)

const (
	dblockSuffix = ".dblock.zip"
	dindexSuffix = ".dindex.zip"
	dlistSuffix  = ".dlist.zip"

	// randomNameAttempts 限制随机卷名冲突时的重试次数；16 字节随机数
	// 实际碰撞概率可以忽略。
	randomNameAttempts = 10
	// dlistNameAttempts 限制同一秒内 dlist 名称的递增次数。
	dlistNameAttempts = 10000
)

// randomHex 返回 16 字节 crypto/rand 的小写 hex（32 字符）。
func randomHex() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("生成随机卷标识失败: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// allocateRandomName 生成 {taskid}_{marker}{32位hex}{suffix} 形式的卷名，
// 并确保布局中的正式路径不存在同名文件。dblock/dindex 的检查目标在子目录。
func allocateRandomName(targetDir, taskID, marker, suffix string) (string, error) {
	for i := 0; i < randomNameAttempts; i++ {
		id, err := randomHex()
		if err != nil {
			return "", err
		}
		name := taskID + "_" + marker + id + suffix
		exists, err := pathExists(Path(targetDir, name))
		if err != nil {
			return "", err
		}
		if !exists {
			return name, nil
		}
	}
	return "", fmt.Errorf("生成 %s 卷名失败：连续 %d 次随机名冲突", suffix, randomNameAttempts)
}

// allocateDListName 按本地时间生成 {taskid}_{YYYYMMDD_HHMMSS}.dlist.zip；
// 同一秒已存在时依次追加 _2、_3。dlist 始终存放在目标目录根目录。
func allocateDListName(targetDir, taskID string, ts time.Time) (string, error) {
	base := taskID + "_" + ts.Local().Format("20060102_150405")
	for i := 1; i <= dlistNameAttempts; i++ {
		name := base
		if i > 1 {
			name = fmt.Sprintf("%s_%d", base, i)
		}
		name += dlistSuffix

		exists, err := pathExists(Path(targetDir, name))
		if err != nil {
			return "", err
		}
		if !exists {
			return name, nil
		}
	}
	return "", fmt.Errorf("同一秒内的清单卷名冲突过多: %s", base)
}

// pathExists 判断路径是否存在；只把“不存在”视为 False。
func pathExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("检查卷文件是否存在失败 %s: %w", path, err)
}
