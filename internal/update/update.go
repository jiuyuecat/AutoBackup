// Package update 实现 Level 1 检查更新：并发查询 GitHub 与 Gitee 的公开
// Releases 列表 API，按 SemVer 比较本地版本并返回最新发布信息。
//
// 版本规则：
//   - 正式线：v1.2.7 -> v1.2.8 -> v1.2.9
//   - 测试线：v1.2.8-001 -> v1.2.8-002 -> v1.2.8（序号按数值比较，允许前导零）
//   - 标准排序：正式版优先于同版本的任一预发布，序号大者更新。
//
// 本包只做“检查”：不下载、不替换、不写磁盘。网络不可用时返回错误，由
// HTTP 层映射为 503；调用方不应因此阻塞其他功能。
package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 数据源地址。生产值固定，测试通过 Checker 字段或包级变量注入替身。
const (
	githubReleasesURL = "https://api.github.com/repos/jiuyuecat/AutoBackup/releases?per_page=20"
	giteeReleasesURL  = "https://gitee.com/api/v5/repos/jiuyuecat/AutoBackup/releases?per_page=20"
)

// 包级变量仅仅为了让本包测试可替换地址；生产代码使用上面的常量。
var (
	githubEndpoint = githubReleasesURL
	giteeEndpoint  = giteeReleasesURL
)

// 状态取值，供前端直接判断。
const (
	StatusUpdateAvailable = "update_available"
	StatusUpToDate        = "up_to_date"
	StatusNoReleases      = "no_releases"
	StatusDevBuild        = "dev_build"
)

const (
	requestTimeout   = 8 * time.Second
	maxResponseBytes = 4 << 20 // 4 MiB，防止异常响应拖垮内存
	userAgent        = "autobackup"
)

// errNoRelease 表示该源返回 404：仓库存在但没有任何发布。
var errNoRelease = errors.New("该源暂无发布")

// Asset 是发布附件，字段名对前端固定。
type Asset struct {
	Name string `json:"name"`
	URL  string `json:"url"`
	Size int64  `json:"size"`
}

// Result 是 /api/update/check 的响应体。
type Result struct {
	OK             bool     `json:"ok"`
	Status         string   `json:"status"`
	CurrentVersion string   `json:"current_version"`
	LatestVersion  string   `json:"latest_version"`
	PublishedAt    string   `json:"published_at"`
	ReleaseNotes   string   `json:"release_notes"`
	ReleaseURL     string   `json:"release_url"`
	DownloadGitHub string   `json:"download_url_github"`
	Assets         []Asset  `json:"assets"`
	SourcesChecked []string `json:"sources_checked"`
	SourcesOK      []string `json:"sources_ok"`
}

// Checker 负责查询发布源。零值可直接使用：地址为空时回退到生产地址，
// HTTP 为 nil 时使用带 8 秒超时的默认客户端。
type Checker struct {
	GitHubURL string
	GiteeURL  string
	HTTP      *http.Client
}

// release 同时兼容 GitHub 与 Gitee 的字段差异：Gitee 用 created_at 而不是
// published_at；prerelease 在 Gitee 上可能缺失，用指针区分“false”与“未提供”。
type release struct {
	TagName     string        `json:"tag_name"`
	Name        string        `json:"name"`
	PublishedAt string        `json:"published_at"`
	CreatedAt   string        `json:"created_at"`
	Body        string        `json:"body"`
	HTMLURL     string        `json:"html_url"`
	Prerelease  *bool         `json:"prerelease"`
	Assets      []releaseItem `json:"assets"`
}

type releaseItem struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Size               int64  `json:"size"`
}

// version 是 strict SemVer 的简化模型：三段数字 + 可选的纯数字预发布序号。
// 不支持 SemVer 的字母/连字符标识符，这类 tag 会被跳过。
type version struct {
	major, minor, patch int
	prerelease          bool
	seq                 int
}

// candidate 是某个源成功解析出的发布。
type candidate struct {
	source      string
	tag         string
	version     version
	prerelease  bool // 综合 tag 与 API 字段后的最终判定
	publishedAt time.Time
	published   string
	notes       string
	htmlURL     string
	assets      []Asset
}

// Check 使用生产地址查询两个源。currentVersion 为本地版本字符串，
// includePrerelease 为 false 时只考虑正式版。
func Check(ctx context.Context, currentVersion string, includePrerelease bool) (Result, error) {
	c := Checker{GitHubURL: githubEndpoint, GiteeURL: giteeEndpoint}
	return c.Check(ctx, currentVersion, includePrerelease)
}

// Check 并发查询两个源的 releases 列表并合并结果。
//
// 语义：
//   - 本地版本无法解析（dev/unknown/空等）时直接返回 dev_build，不发起网络请求；
//   - 无法解析的 tag 单独跳过，不影响同一源中其它有效发布；
//   - includePrerelease=false 时过滤掉所有预发布；本地版本若本身是预发布，
//     仍用其完整版本（含序号）参与比较，避免错误的降级提示；
//   - 两个源都没有有效发布时返回 no_releases；
//   - 没有任何成功源且存在网络/解析错误时返回 error，由 HTTP 层映射为 503。
func (c Checker) Check(ctx context.Context, currentVersion string, includePrerelease bool) (Result, error) {
	current := strings.TrimSpace(currentVersion)
	result := Result{
		OK:             true,
		CurrentVersion: current,
		Assets:         []Asset{},
		SourcesChecked: []string{"github", "gitee"},
		SourcesOK:      []string{},
	}

	localVersion, ok := parseVersion(current)
	if !ok {
		// dev/unknown/空或无法解析的本地版本：没有可比较的基准，
		// 不发起网络请求，也不把网络故障暴露给开发者。
		result.Status = StatusDevBuild
		result.SourcesChecked = []string{}
		return result, nil
	}

	type sourceOutcome struct {
		source     string
		candidates []candidate
		err        error
	}
	outcomes := make([]sourceOutcome, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		cands, err := c.fetch(ctx, "github", c.githubURL(), true)
		outcomes[0] = sourceOutcome{source: "github", candidates: cands, err: err}
	}()
	go func() {
		defer wg.Done()
		cands, err := c.fetch(ctx, "gitee", c.giteeURL(), false)
		outcomes[1] = sourceOutcome{source: "gitee", candidates: cands, err: err}
	}()
	wg.Wait()

	var (
		best        *candidate
		hardFailure []string
	)
	for _, out := range outcomes {
		switch {
		case out.err == nil:
			result.SourcesOK = append(result.SourcesOK, out.source)
			for i := range out.candidates {
				cand := &out.candidates[i]
				if !includePrerelease && cand.prerelease {
					continue
				}
				if betterCandidate(cand, best) {
					best = cand
				}
			}
		case errors.Is(out.err, errNoRelease):
			// 该源 404：视为没有发布，既不算成功也不算硬失败。
		case out.err != nil:
			hardFailure = append(hardFailure, fmt.Sprintf("%s: %v", out.source, out.err))
		}
	}

	if best == nil {
		if len(hardFailure) > 0 && len(result.SourcesOK) == 0 {
			return Result{}, fmt.Errorf("检查更新失败: %s", strings.Join(hardFailure, "; "))
		}
		result.Status = StatusNoReleases
		return result, nil
	}

	result.Status = StatusUpToDate
	if compareVersion(best.version, localVersion) > 0 {
		result.Status = StatusUpdateAvailable
	}
	result.LatestVersion = best.tag
	result.PublishedAt = best.published
	result.ReleaseNotes = best.notes
	result.ReleaseURL = releaseURL(best)
	result.DownloadGitHub = downloadURLGitHub
	result.Assets = best.assets
	return result, nil
}

func (c Checker) githubURL() string {
	if strings.TrimSpace(c.GitHubURL) != "" {
		return c.GitHubURL
	}
	return githubReleasesURL
}

func (c Checker) giteeURL() string {
	if strings.TrimSpace(c.GiteeURL) != "" {
		return c.GiteeURL
	}
	return giteeReleasesURL
}

func (c Checker) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: requestTimeout}
}

// fetch 查询单个源的 releases 列表。404 返回 errNoRelease 哨兵，其他异常与
// 非 200 返回普通错误。列表内无法解析的 tag 会被跳过；全部无效时返回空列表
// 而不是错误（该源成功响应，只是没有可用的发布）。
func (c Checker) fetch(ctx context.Context, source, endpoint string, github bool) ([]candidate, error) {
	reqCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	if github {
		req.Header.Set("Accept", "application/vnd.github+json")
	}

	resp, err := c.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, errNoRelease
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	var releases []release
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&releases); err != nil {
		return nil, fmt.Errorf("解析响应失败: %w", err)
	}

	cands := make([]candidate, 0, len(releases))
	for _, rel := range releases {
		ver, ok := parseVersion(rel.TagName)
		if !ok {
			continue
		}

		published := rel.PublishedAt
		if published == "" {
			published = rel.CreatedAt
		}

		// 预发布判定：tag 携带 -SEQ 即为预发布；API 的 prerelease 布尔值
		// 若为 true 同样视为预发布（Gitee 可能不提供该字段）。
		prerelease := ver.prerelease
		if rel.Prerelease != nil && *rel.Prerelease {
			prerelease = true
		}

		cand := candidate{
			source:      source,
			tag:         strings.TrimSpace(rel.TagName),
			version:     ver,
			prerelease:  prerelease,
			publishedAt: parseTime(published),
			published:   published,
			notes:       rel.Body,
			htmlURL:     rel.HTMLURL,
			assets:      make([]Asset, 0, len(rel.Assets)),
		}
		for _, item := range rel.Assets {
			cand.assets = append(cand.assets, Asset{
				Name: item.Name,
				URL:  item.BrowserDownloadURL,
				Size: item.Size,
			})
		}
		cands = append(cands, cand)
	}
	return cands, nil
}

// betterCandidate 判断 a 是否应替换 current：版本高者优先，版本相同取
// published_at 较新者；完全无法区分时保留先出现的（github 优先）。
func betterCandidate(a, current *candidate) bool {
	if current == nil {
		return true
	}
	if cmp := compareVersion(a.version, current.version); cmp != 0 {
		return cmp > 0
	}
	return a.publishedAt.After(current.publishedAt)
}

// 产物随仓库发布在 bin/ 目录（Gitee API 不支持 Release 附件上传），
// 国内走 Gitee、国外走 GitHub，两边由镜像自动同步。
const (
	downloadURL       = "https://gitee.com/jiuyuecat/AutoBackup/tree/main/bin"
	downloadURLGitHub = "https://github.com/jiuyuecat/AutoBackup/tree/main/bin"
)

// releaseURL 返回国内（Gitee）下载入口。
func releaseURL(_ *candidate) string {
	return downloadURL
}

func parseTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// parseVersion 解析 `v?MAJOR.MINOR.PATCH(-SEQ)?`：
//   - 可选 v/V 前缀；
//   - 三段数字必须齐全（strict），major/minor/patch 不允许前导零；
//   - 可选 `-SEQ`，SEQ 为纯数字（001）或 devN（dev1），按数值保存；
//   - 构建元数据 `+...` 被忽略。
//
// 任何不符合上述格式的输入（包括 rc1、dirty 等字母后缀）都返回 false。
func parseVersion(s string) (version, bool) {
	var out version
	s = strings.TrimSpace(s)
	if s == "" {
		return version{}, false
	}
	if s[0] == 'v' || s[0] == 'V' {
		s = s[1:]
	}
	if i := strings.IndexByte(s, '+'); i >= 0 {
		s = s[:i]
	}
	if i := strings.IndexByte(s, '-'); i >= 0 {
		core, pre := s[:i], s[i+1:]
		seq, ok := parseSequence(pre)
		if !ok {
			return version{}, false
		}
		out.prerelease = true
		out.seq = seq
		s = core
	}

	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return version{}, false
	}
	nums := [3]int{}
	for i, part := range parts {
		if part == "" {
			return version{}, false
		}
		for j := 0; j < len(part); j++ {
			if part[j] < '0' || part[j] > '9' {
				return version{}, false
			}
		}
		if len(part) > 1 && part[0] == '0' {
			return version{}, false
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return version{}, false
		}
		nums[i] = n
	}
	out.major, out.minor, out.patch = nums[0], nums[1], nums[2]
	return out, true
}

// parseSequence 解析预发布序号，两种写法等价：
//   - 纯数字：001 / 002（允许前导零，002 == 2）；
//   - dev 前缀：dev1 / dev2（1 == 1，dev2 > dev1）。
//
// 两者都归一化为同一个整数序号，因此 dev1 与 001 视为同序号、排序一致。
func parseSequence(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	// 兼容旧的纯数字写法与新的 devN 写法。
	if strings.HasPrefix(strings.ToLower(s), "dev") {
		s = s[3:]
	}
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// compareVersion 按 major -> minor -> patch -> 正式版优先 -> 序号 排序。
func compareVersion(a, b version) int {
	if cmp := cmpInt(a.major, b.major); cmp != 0 {
		return cmp
	}
	if cmp := cmpInt(a.minor, b.minor); cmp != 0 {
		return cmp
	}
	if cmp := cmpInt(a.patch, b.patch); cmp != 0 {
		return cmp
	}
	if a.prerelease != b.prerelease {
		if a.prerelease {
			return -1 // 预发布低于同版本正式版
		}
		return 1
	}
	return cmpInt(a.seq, b.seq)
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}
