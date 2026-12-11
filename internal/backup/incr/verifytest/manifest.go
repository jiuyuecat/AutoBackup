package verifytest

import (
	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/volume"
)

// verifyManifestState 保存首个成功读取的 manifest，用于跨卷一致性比较。
type verifyManifestState struct {
	ref    *volume.Manifest
	volume string
}

// checkManifest 校验单个卷的 manifest，并与首个卷比较关键字段。
//
// volume 类型各卷不同，因此不跨卷比较 VolumeType；其余字段应完全一致。
func (v *verifier) checkManifest(m volume.Manifest, name, wantType string) {
	if m.Format != core.Format {
		v.errorf("卷 %s 的 manifest format 为 %q，期望 %s", name, m.Format, core.Format)
	}
	if m.VolumeType != wantType {
		v.errorf("卷 %s 的 manifest volume_type 为 %q，期望 %q", name, m.VolumeType, wantType)
	}
	if v.opts.Task.ID != "" && m.TaskID != v.opts.Task.ID {
		v.errorf("卷 %s 的 manifest task_id 为 %q，期望 %q", name, m.TaskID, v.opts.Task.ID)
	}
	if m.Blocksize <= 0 {
		v.errorf("卷 %s 的 manifest blocksize %d 无效", name, m.Blocksize)
	} else if v.blocksize > 0 && m.Blocksize != v.blocksize {
		v.errorf("卷 %s 的 manifest blocksize %d 与索引库配置 %d 不一致",
			name, m.Blocksize, v.blocksize)
	}
	if m.HashAlgorithm != core.HashAlgorithm {
		v.errorf("卷 %s 的 manifest hash_algorithm 为 %q，期望 %s",
			name, m.HashAlgorithm, core.HashAlgorithm)
	}
	if m.Compression != core.Compression {
		v.warnf("卷 %s 的 manifest compression 为 %q，期望 %s",
			name, m.Compression, core.Compression)
	}
	if m.SourceOS != "windows" && m.SourceOS != "linux" {
		v.warnf("卷 %s 的 manifest source_os 为 %q，期望 windows 或 linux",
			name, m.SourceOS)
	}

	if v.manifest.ref == nil {
		copy := m
		v.manifest.ref = &copy
		v.manifest.volume = name
		return
	}
	if v.manifest.volume == name {
		return
	}

	ref := v.manifest.ref
	refName := v.manifest.volume
	if ref.TaskID != m.TaskID {
		v.errorf("卷 %s 的 manifest task_id %q 与卷 %s 的 %q 不一致",
			name, m.TaskID, refName, ref.TaskID)
	}
	if ref.Blocksize != m.Blocksize {
		v.errorf("卷 %s 的 manifest blocksize %d 与卷 %s 的 %d 不一致",
			name, m.Blocksize, refName, ref.Blocksize)
	}
	if ref.HashAlgorithm != m.HashAlgorithm {
		v.errorf("卷 %s 的 manifest hash_algorithm %q 与卷 %s 的 %q 不一致",
			name, m.HashAlgorithm, refName, ref.HashAlgorithm)
	}
	if ref.Compression != m.Compression {
		v.warnf("卷 %s 的 manifest compression %q 与卷 %s 的 %q 不一致",
			name, m.Compression, refName, ref.Compression)
	}
	if ref.SourceOS != m.SourceOS {
		v.warnf("卷 %s 的 manifest source_os %q 与卷 %s 的 %q 不一致",
			name, m.SourceOS, refName, ref.SourceOS)
	}
}
