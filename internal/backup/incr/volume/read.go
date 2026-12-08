package volume

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"autobackup/internal/backup/incr/core"
)

// openZip 打开卷并统一错误上下文。
func openZip(path, kind string) (*zip.ReadCloser, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, fmt.Errorf("打开%s失败 %s: %w", kind, path, err)
	}
	return zr, nil
}

// readZipEntry 读取一个完整条目；zip 读取过程会校验 CRC。
func readZipEntry(file *zip.File) ([]byte, error) {
	reader, err := file.Open()
	if err != nil {
		return nil, fmt.Errorf("打开 zip 条目 %s 失败: %w", file.Name, err)
	}
	defer func() { _ = reader.Close() }()

	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("读取 zip 条目 %s 失败: %w", file.Name, err)
	}
	return data, nil
}

// unmarshalJSON 解析卷内 JSON；调用方补充卷路径上下文。
func unmarshalJSON(name string, data []byte, value any) error {
	if err := json.Unmarshal(data, value); err != nil {
		return fmt.Errorf("解析 %s 失败: %w", name, err)
	}
	return nil
}

// readManifest 读取 manifest.json 并校验格式与卷类型。
func readManifest(zr *zip.Reader, path, wantType string) (Manifest, error) {
	var entry *zip.File
	for _, file := range zr.File {
		if file.Name != manifestName {
			continue
		}
		if entry != nil {
			return Manifest{}, fmt.Errorf("卷 %s 包含重复的 %s", path, manifestName)
		}
		entry = file
	}
	if entry == nil {
		return Manifest{}, fmt.Errorf("卷 %s 缺少 %s", path, manifestName)
	}

	data, err := readZipEntry(entry)
	if err != nil {
		return Manifest{}, err
	}
	var manifest Manifest
	if err := unmarshalJSON(manifestName, data, &manifest); err != nil {
		return Manifest{}, fmt.Errorf("解析卷 %s 的 manifest.json 失败: %w", path, err)
	}
	if manifest.Format != core.Format {
		return Manifest{}, fmt.Errorf("卷 %s 的格式 %q 不受支持：期望 %s", path, manifest.Format, core.Format)
	}
	if manifest.VolumeType != wantType {
		return Manifest{}, fmt.Errorf("卷 %s 的类型 %q 与预期 %q 不符", path, manifest.VolumeType, wantType)
	}
	if manifest.Blocksize <= 0 {
		return Manifest{}, fmt.Errorf("卷 %s 的 blocksize %d 无效", path, manifest.Blocksize)
	}
	return manifest, nil
}

// ReadBlock 从 dblock 中按条目名读取一个块，并重新计算 SHA256 校验内容。
//
// 条目缺失、zip 损坏或哈希不一致都返回中文错误，调用方（恢复流程）
// 应把该文件标记为失败而不是静默使用损坏数据。
func ReadBlock(path, hash string) ([]byte, error) {
	if hash == "" {
		return nil, errors.New("块哈希不能为空")
	}

	zr, err := openZip(path, "数据卷")
	if err != nil {
		return nil, err
	}
	defer func() { _ = zr.Close() }()

	var entry *zip.File
	for _, file := range zr.File {
		if file.Name == hash {
			entry = file
			break
		}
	}
	if entry == nil {
		return nil, fmt.Errorf("数据卷 %s 中缺少块 %s", path, hash)
	}

	data, err := readZipEntry(entry)
	if err != nil {
		return nil, err
	}
	if actual := core.HashBase64(data); actual != hash {
		return nil, fmt.Errorf("数据卷 %s 的块 %s 校验失败：实际哈希 %s", path, hash, actual)
	}
	return data, nil
}
