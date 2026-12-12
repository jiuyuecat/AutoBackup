package repair

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"time"

	"autobackup/internal/backup/incr/index"
)

// verifyPlanData 是 verify 落盘的块级修复计划。
//
// 只存元信息（hash/size/ID 与卷名/大小/哈希/修改时间），不存块内容；内存与
// 磁盘开销都与块数量同阶，与备份数据总量无关。修复端据此重建 blockVolumeState，
// 跳过整轮 dblock 读取与哈希，只做一次轻量的卷签名一致性确认（stat 级）。
type verifyPlanData struct {
	Version      int                   `json:"version"`
	TaskID       string                `json:"task_id"`
	Signature    string                `json:"signature"`
	Blocks       []plannedBlockVolume  `json:"blocks"`
	IndexVolumes []plannedSimpleVolume `json:"index_volumes,omitempty"`
	FileVolumes  []plannedSimpleVolume `json:"file_volumes,omitempty"`
}

const verifyPlanVersion = 1

// verifyPlanTTL 是修复计划的有效期。超过 TTL 的计划视为陈旧，直接回退完整
// 校验；防止作业重启/长时间搁置后拿旧计划修复已变化的卷。
const verifyPlanTTL = 24 * time.Hour

type plannedSimpleVolume struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Type    string `json:"type"`
	Size    int64  `json:"size"`
	Hash    string `json:"hash"`
	Bad     bool   `json:"bad"`
	Problem string `json:"problem,omitempty"`
	Exists  bool   `json:"exists"`
	Actual  int64  `json:"actual"`
	MTimeNS int64  `json:"mtime_ns"`
	// StatOK 表示落盘计划时对卷文件做 stat 成功，Actual/MTimeNS 可信。
	// 旧计划没有该字段，解析后为 false，从而让所有存在卷判为不可复用，
	// 回退完整 inspect ——这是刻意的安全方向：宁可慢，不可拿残缺基线修错。
	StatOK bool `json:"stat_ok,omitempty"`
}

type plannedBlockVolume struct {
	Volume      plannedSimpleVolume `json:"volume"`
	ManifestBad bool                `json:"manifest_bad"`
	GoodKeys    []plannedBlockKey   `json:"good_keys"`
	Missing     []plannedBlock      `json:"missing"`
	IndexIDs    []int64             `json:"index_ids"`
}

type plannedBlockKey struct {
	Hash string `json:"hash"`
	Size int64  `json:"size"`
}

type plannedBlock struct {
	ID       int64  `json:"id"`
	Hash     string `json:"hash"`
	Size     int64  `json:"size"`
	VolumeID int64  `json:"volume_id"`
}

// volumeSignature 用所有卷的 ID/type/name/size/hash 汇总一个稳定签名。签名把
// 计划绑定到 verify 时看到的索引库卷集合；repair 应用前重算并比对，卷集合发生
// 任何变化即视为计划陈旧，回退到完整 inspect。
func (r *runner) volumeSignature(ctx context.Context, vols []index.RemoteVolume) (string, error) {
	items := make([]string, 0, len(vols))
	for _, vol := range vols {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		items = append(items, fmt.Sprintf("%d|%s|%s|%d|%s", vol.ID, vol.Type, vol.Name, vol.Size, vol.Hash))
	}
	sort.Strings(items)
	h := sha256.New()
	for _, item := range items {
		_, _ = h.Write([]byte(item))
		_, _ = h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// saveVerifyPlan 在 verify 结束时落盘块级修复计划。失败只记 warning，不影响
// 校验报告本身；下次 repair 会回退到完整扫描。
func (r *runner) saveVerifyPlan(ctx context.Context) {
	if !r.opts.VerifyOnly {
		return
	}
	plan, err := r.buildVerifyPlan(ctx)
	if err != nil {
		r.warn("保存校验修复计划失败: %v", err)
		return
	}
	payload, err := json.Marshal(plan)
	if err != nil {
		r.warn("序列化校验修复计划失败: %v", err)
		return
	}
	if err := r.db.SaveVerifyPlan(ctx, index.VerifyPlan{
		Signature: plan.Signature,
		CreatedAt: r.now().UTC().Format(time.RFC3339),
		Payload:   string(payload),
	}); err != nil {
		r.warn("写入校验修复计划失败: %v", err)
		return
	}
	r.verifyPlanSaved = true
}

// buildVerifyPlan 从 runner 当前校验结果生成计划数据。
func (r *runner) buildVerifyPlan(ctx context.Context) (verifyPlanData, error) {
	vols := make([]index.RemoteVolume, 0, len(r.volumeByID))
	for _, vol := range r.volumeByID {
		vols = append(vols, vol)
	}
	signature, err := r.volumeSignature(ctx, vols)
	if err != nil {
		return verifyPlanData{}, err
	}

	plan := verifyPlanData{
		Version:      verifyPlanVersion,
		TaskID:       r.task.ID,
		Signature:    signature,
		Blocks:       make([]plannedBlockVolume, 0, len(r.blockVolumes)),
		IndexVolumes: make([]plannedSimpleVolume, 0, len(r.indexVolumes)),
		FileVolumes:  make([]plannedSimpleVolume, 0, len(r.fileVolumes)),
	}
	for _, fv := range r.fileVolumes {
		plan.FileVolumes = append(plan.FileVolumes, simpleFromState(*fv))
	}
	for _, iv := range r.indexVolumes {
		plan.IndexVolumes = append(plan.IndexVolumes, simpleFromState(*iv))
	}
	for _, bv := range r.blockVolumes {
		pb := plannedBlockVolume{
			Volume:      simpleFromState(bv.volumeState),
			ManifestBad: bv.manifestBad,
			GoodKeys:    make([]plannedBlockKey, 0, len(bv.goodKeys)),
			Missing:     make([]plannedBlock, 0, len(bv.missing)),
			IndexIDs:    make([]int64, 0, len(bv.indexVolumes)),
		}
		for key := range bv.goodKeys {
			pb.GoodKeys = append(pb.GoodKeys, plannedBlockKey{Hash: key.hash, Size: key.size})
		}
		sort.Slice(pb.GoodKeys, func(i, j int) bool {
			if pb.GoodKeys[i].Hash != pb.GoodKeys[j].Hash {
				return pb.GoodKeys[i].Hash < pb.GoodKeys[j].Hash
			}
			return pb.GoodKeys[i].Size < pb.GoodKeys[j].Size
		})
		for _, block := range bv.missing {
			pb.Missing = append(pb.Missing, plannedBlock{
				ID: block.ID, Hash: block.Hash, Size: block.Size, VolumeID: block.VolumeID,
			})
		}
		for _, iv := range bv.indexVolumes {
			pb.IndexIDs = append(pb.IndexIDs, iv.ID)
		}
		plan.Blocks = append(plan.Blocks, pb)
	}
	return plan, nil
}

func simpleFromState(st volumeState) plannedSimpleVolume {
	p := plannedSimpleVolume{
		ID: st.vol.ID, Name: st.vol.Name, Type: st.vol.Type,
		Size: st.vol.Size, Hash: st.vol.Hash,
		Bad: st.bad, Problem: st.problem,
		Exists: st.exists, Actual: st.actual,
	}
	if st.path != "" {
		if info, err := os.Stat(st.path); err == nil {
			p.MTimeNS = info.ModTime().UnixNano()
			p.StatOK = true
		}
	}
	return p
}

func simpleToVolume(p plannedSimpleVolume) index.RemoteVolume {
	return index.RemoteVolume{
		ID: p.ID, Name: p.Name, Type: p.Type,
		Size: p.Size, Hash: p.Hash, State: "uploaded",
	}
}

func simpleToState(p plannedSimpleVolume) volumeState {
	return volumeState{
		vol: simpleToVolume(p), exists: p.Exists,
		actual: p.Actual, bad: p.Bad, problem: p.Problem,
	}
}

// applyVerifyPlan 尝试复用上次 verify 的计划。返回 true 表示已成功应用，
// 调用方跳过 inspect；任何不一致都返回 false，让调用方回退完整扫描。
//
// 一致性确认分三层：
//  1. 计划的签名与当前索引库卷集合签名一致（防止卷增删/索引变化）；
//  2. 计划未过期（TTL）；
//  3. 计划涉及的每个卷在磁盘上做 stat 级确认：存在性与大小/修改时间未变。
//     不重新读取块内容、不整文件哈希，这是复用方案相对 inspect 的主要收益。
func (r *runner) applyVerifyPlan(ctx context.Context) bool {
	row, err := r.db.GetVerifyPlan(ctx)
	if err != nil {
		return false
	}
	var plan verifyPlanData
	if err := json.Unmarshal([]byte(row.Payload), &plan); err != nil {
		r.warn("解析校验修复计划失败，将重新完整校验: %v", err)
		_ = r.db.DeleteVerifyPlan(ctx)
		return false
	}
	if plan.Version != verifyPlanVersion || plan.TaskID != r.task.ID {
		_ = r.db.DeleteVerifyPlan(ctx)
		return false
	}
	if row.Signature != plan.Signature {
		_ = r.db.DeleteVerifyPlan(ctx)
		return false
	}
	// created_at 无法解析时不能跳过 TTL 校验：畸形时间戳可能掩盖陈旧计划，
	// 直接判为无效并回退完整 inspect（与版本/任务ID 不匹配的处理一致）。
	created, err := time.Parse(time.RFC3339, row.CreatedAt)
	if err != nil {
		_ = r.db.DeleteVerifyPlan(ctx)
		return false
	}
	if r.now().Sub(created) > verifyPlanTTL || created.After(r.now().Add(time.Hour)) {
		_ = r.db.DeleteVerifyPlan(ctx)
		return false
	}

	// 用当前索引库卷集合重算签名，确认期间卷集合未变化。
	all, err := r.db.ListVolumes(ctx, "")
	if err != nil {
		return false
	}
	currentSignature, err := r.volumeSignature(ctx, all)
	if err != nil {
		return false
	}
	if currentSignature != plan.Signature {
		_ = r.db.DeleteVerifyPlan(ctx)
		return false
	}
	for _, vol := range all {
		r.volumeByID[vol.ID] = vol
	}

	// 轻量磁盘确认：每个相关卷的存在/大小/修改时间与 verify 时一致。
	if !r.validateVolumeSignature(ctx, &plan) {
		_ = r.db.DeleteVerifyPlan(ctx)
		return false
	}

	if err := r.restorePlanState(ctx, &plan); err != nil {
		r.warn("重建修复计划状态失败，将重新完整校验: %v", err)
		_ = r.db.DeleteVerifyPlan(ctx)
		return false
	}
	r.verifyPlanUsed = true
	return true
}

// validateVolumeSignature 对计划涉及的卷做轻量一致性确认：文件存在，且
// verify 时记录的修改时间/大小与当前一致。不读取块内容。
func (r *runner) validateVolumeSignature(ctx context.Context, plan *verifyPlanData) bool {
	check := func(p plannedSimpleVolume) bool {
		if err := ctx.Err(); err != nil {
			return false
		}
		if p.ID <= 0 {
			return true
		}
		// verify 时就不存在的卷（坏卷被删除/损坏）：复用计划正是为了修它，
		// 不能因为文件仍不存在而把计划判为陈旧。
		if !p.Exists {
			return true
		}
		// verify 时卷存在但 stat 失败：没有可信的大小/修改时间基线，
		// 无法确认卷在此期间未被改写，一律回退完整 inspect。
		if !p.StatOK {
			return false
		}
		vol, ok := r.volumeByID[p.ID]
		if !ok || vol.Name != p.Name {
			return false
		}
		path, err := volumePath(r.task.TargetPath, vol.Name)
		if err != nil {
			return false
		}
		info, err := os.Stat(path)
		if err != nil {
			return false
		}
		// 基线大小优先取 verify 时 stat 到的实际大小，索引库记录为 0（未知）
		// 时才回退到元数据大小；两者都不可知则无法确认，判为不可复用。
		baseline := p.Actual
		if baseline <= 0 {
			baseline = vol.Size
		}
		if baseline <= 0 || info.Size() != baseline {
			return false
		}
		// 修改时间必须比对：卷被原地改写而大小不变时，mtime 是唯一信号。
		// StatOK 为 true 却没有 mtime 基线属于异常，同样回退。
		if p.MTimeNS <= 0 || info.ModTime().UnixNano() != p.MTimeNS {
			return false
		}
		return true
	}
	for _, pb := range plan.Blocks {
		if !check(pb.Volume) {
			return false
		}
	}
	for _, iv := range plan.IndexVolumes {
		if !check(iv) {
			return false
		}
	}
	for _, fv := range plan.FileVolumes {
		if !check(fv) {
			return false
		}
	}
	return true
}

// restorePlanState 根据计划重建 runner 的校验态，供影响分析与修复阶段使用。
func (r *runner) restorePlanState(ctx context.Context, plan *verifyPlanData) error {
	for _, p := range plan.FileVolumes {
		st := simpleToState(p)
		path, err := volumePath(r.task.TargetPath, st.vol.Name)
		if err != nil {
			return err
		}
		st.path = path
		r.fileVolumes = append(r.fileVolumes, &st)
	}
	for _, p := range plan.IndexVolumes {
		st := simpleToState(p)
		path, err := volumePath(r.task.TargetPath, st.vol.Name)
		if err != nil {
			return err
		}
		st.path = path
		r.indexVolumes = append(r.indexVolumes, &st)
	}

	for _, pb := range plan.Blocks {
		bv := &blockVolumeState{
			volumeState: simpleToState(pb.Volume),
			goodKeys:    make(map[blockKey]bool, len(pb.GoodKeys)),
			missing:     make([]index.Block, 0, len(pb.Missing)),
			affected:    make(map[string]bool),
			versions:    make(map[string]bool),
			manifestBad: pb.ManifestBad,
		}
		path, err := volumePath(r.task.TargetPath, bv.vol.Name)
		if err != nil {
			return err
		}
		bv.path = path
		for _, key := range pb.GoodKeys {
			bv.goodKeys[blockKey{hash: key.Hash, size: key.Size}] = true
		}
		for _, block := range pb.Missing {
			bv.missing = append(bv.missing, index.Block{
				ID: block.ID, Hash: block.Hash, Size: block.Size, VolumeID: block.VolumeID,
			})
		}
		for _, id := range pb.IndexIDs {
			iv, ok := r.volumeByID[id]
			if !ok {
				return fmt.Errorf("计划引用的索引卷 %d 不存在", id)
			}
			bv.indexVolumes = append(bv.indexVolumes, iv)
		}
		// blocks 从索引库按卷读取，不落盘、不重新读卷内容。
		blocks, err := r.db.ListBlocksByVolume(ctx, bv.vol.ID)
		if err != nil {
			return err
		}
		bv.blocks = blocks
		r.blockVolumes = append(r.blockVolumes, bv)
		r.blocksTotal += len(blocks)
		r.blocksChecked += len(blocks)
	}

	// 复用路径不重新校验卷，分母按已校验卷数设置，预留 1 个收尾名额。
	r.volumesTotal = len(plan.FileVolumes) + len(plan.Blocks) + len(plan.IndexVolumes) + 1
	r.volumesChecked = len(plan.FileVolumes) + len(plan.Blocks) + len(plan.IndexVolumes)
	r.finalizeInspectReport()
	return nil
}

// clearVerifyPlan 在修复成功后删除计划，避免陈旧计划长期驻留。
func (r *runner) clearVerifyPlan(ctx context.Context) {
	if err := r.db.DeleteVerifyPlan(ctx); err != nil {
		r.warn("清理校验修复计划失败: %v", err)
	}
}
