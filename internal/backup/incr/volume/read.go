package volume

import (
	"archive/zip"
	"encoding/json"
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

// readManifest 读取 manifest.json 并校验格式与卷类型。
