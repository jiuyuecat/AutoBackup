package update

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// releaseFixture 拼一个最小 release 对象，便于各用例只关心差异字段。
type releaseFixture struct {
	TagName     string        `json:"tag_name"`
	PublishedAt string        `json:"published_at,omitempty"`
	CreatedAt   string        `json:"created_at,omitempty"`
	Body        string        `json:"body,omitempty"`
	HTMLURL     string        `json:"html_url,omitempty"`
	Prerelease  *bool         `json:"prerelease,omitempty"`
	Assets      []releaseItem `json:"assets,omitempty"`
}

func boolPtr(v bool) *bool { return &v }

func newListServer(t *testing.T, status int, releases []releaseFixture) *httptest.Server {
	t.Helper()
	if releases == nil {
		releases = []releaseFixture{}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(releases); err != nil {
			t.Errorf("编码替身响应失败: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newChecker(gh, gitee string) Checker {
	return Checker{
		GitHubURL: gh,
		GiteeURL:  gitee,
		HTTP:      &http.Client{Timeout: 2 * time.Second},
	}
}

func TestUpdateVersionOrdering(t *testing.T) {
	ordered := []string{
		"v1.2.7",
		"v1.2.8-dev1",
		"v1.2.8-dev2",
		"v1.2.8",
		"v1.2.9-dev1",
		"v1.2.9",
	}
	for i := 0; i < len(ordered)-1; i++ {
		a, ok := parseVersion(ordered[i])
		if !ok {
			t.Fatalf("parseVersion(%q) 失败", ordered[i])
		}
		b, ok := parseVersion(ordered[i+1])
		if !ok {
			t.Fatalf("parseVersion(%q) 失败", ordered[i+1])
		}
		if cmp := compareVersion(a, b); cmp >= 0 {
			t.Errorf("期望 %s < %s，实际 compare=%d", ordered[i], ordered[i+1], cmp)
		}
		if cmp := compareVersion(b, a); cmp <= 0 {
			t.Errorf("期望 %s > %s，实际 compare=%d", ordered[i+1], ordered[i], cmp)
		}
	}
}

func TestUpdateVersionNumericLeadingZeros(t *testing.T) {
	a, ok := parseVersion("v1.2.8-002")
	if !ok {
		t.Fatal("parseVersion(v1.2.8-002) 失败")
	}
	b, ok := parseVersion("v1.2.8-2")
	if !ok {
		t.Fatal("parseVersion(v1.2.8-2) 失败")
	}
	if cmp := compareVersion(a, b); cmp != 0 {
		t.Errorf("002 与 2 应按数值相等，实际 compare=%d", cmp)
	}
}

func TestUpdateVersionDevEqualsNumeric(t *testing.T) {
	// devN 与旧的数字序号等价：dev2 == 002，dev1 < dev2。
	dev, ok := parseVersion("v1.2.8-dev2")
	if !ok {
		t.Fatal("parseVersion(v1.2.8-dev2) 失败")
	}
	num, ok := parseVersion("v1.2.8-002")
	if !ok {
		t.Fatal("parseVersion(v1.2.8-002) 失败")
	}
	if cmp := compareVersion(dev, num); cmp != 0 {
		t.Errorf("dev2 与 002 应等价，实际 compare=%d", cmp)
	}
	dev1, _ := parseVersion("v1.2.8-dev1")
	if cmp := compareVersion(dev1, dev); cmp >= 0 {
		t.Errorf("dev1 应小于 dev2，实际 compare=%d", cmp)
	}
}

func TestUpdateParseVersion(t *testing.T) {
	cases := []struct {
		in   string
		want version
		ok   bool
	}{
		{"v1.2.7", version{major: 1, minor: 2, patch: 7}, true},
		{"V1.2.7", version{major: 1, minor: 2, patch: 7}, true},
		{"1.2.7", version{major: 1, minor: 2, patch: 7}, true},
		{" v1.2.7 ", version{major: 1, minor: 2, patch: 7}, true},
		{"v1.2.7+dirty", version{major: 1, minor: 2, patch: 7}, true},
		{"v1.2.8-001", version{major: 1, minor: 2, patch: 8, prerelease: true, seq: 1}, true},
		{"v1.2.8-000", version{major: 1, minor: 2, patch: 8, prerelease: true, seq: 0}, true},
		{"v1.2.8-dev1", version{major: 1, minor: 2, patch: 8, prerelease: true, seq: 1}, true},
		{"v1.2.8-dev2", version{major: 1, minor: 2, patch: 8, prerelease: true, seq: 2}, true},
		{"", version{}, false},
		{"dev", version{}, false},
		{"unknown", version{}, false},
		{"1.2.x", version{}, false},
		{"v1..7", version{}, false},
		{"v1.2", version{}, false},       // strict 三段
		{"v2", version{}, false},         // strict 三段
		{"v1.2.7-rc1", version{}, false}, // 只接受数字或 devN 序号
		{"v1.2.7-dirty", version{}, false},
		{"v01.2.7", version{}, false}, // 正式段不允许前导零
		{"v1.2.8-", version{}, false},
	}
	for _, tc := range cases {
		got, ok := parseVersion(tc.in)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Errorf("parseVersion(%q) = %+v, %v；期望 %+v, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestUpdateCheckPicksHighestFromLists(t *testing.T) {
	gh := newListServer(t, http.StatusOK, []releaseFixture{
		{TagName: "v1.2.7", PublishedAt: "2026-01-01T00:00:00Z", Body: "old"},
		{
			TagName:     "v1.2.8",
			PublishedAt: "2026-01-02T00:00:00Z",
			Body:        "github notes",
			HTMLURL:     "https://github.com/jiuyuecat/AutoBackup/releases/tag/v1.2.8",
			Assets:      []releaseItem{{Name: "gh.zip", BrowserDownloadURL: "https://gh/gh.zip", Size: 10}},
		},
	})
	gitee := newListServer(t, http.StatusOK, []releaseFixture{
		{TagName: "v1.2.6", CreatedAt: "2026-01-01T00:00:00+08:00"},
		{
			TagName:   "v1.2.9",
			CreatedAt: "2026-01-03T00:00:00+08:00",
			Body:      "gitee notes",
			HTMLURL:   "https://gitee.com/jiuyuecat/AutoBackup/releases/tag/v1.2.9",
			Assets:    []releaseItem{{Name: "gitee.zip", BrowserDownloadURL: "https://gitee/gitee.zip", Size: 20}},
		},
	})

	res, err := newChecker(gh.URL, gitee.URL).Check(context.Background(), "v1.2.7", false)
	if err != nil {
		t.Fatalf("Check 返回错误: %v", err)
	}
	if !res.OK {
		t.Error("ok 应为 true")
	}
	if res.Status != StatusUpdateAvailable {
		t.Errorf("status = %q，期望 %q", res.Status, StatusUpdateAvailable)
	}
	if res.CurrentVersion != "v1.2.7" {
		t.Errorf("current_version = %q", res.CurrentVersion)
	}
	if res.LatestVersion != "v1.2.9" {
		t.Errorf("latest_version = %q，期望 v1.2.9", res.LatestVersion)
	}
	if res.ReleaseNotes != "gitee notes" {
		t.Errorf("release_notes = %q", res.ReleaseNotes)
	}
	if res.ReleaseURL != downloadURL {
		t.Errorf("release_url = %q，期望 %q", res.ReleaseURL, downloadURL)
	}
	if len(res.Assets) != 1 || res.Assets[0].URL != "https://gitee/gitee.zip" || res.Assets[0].Size != 20 {
		t.Errorf("assets = %+v", res.Assets)
	}
	if res.PublishedAt != "2026-01-03T00:00:00+08:00" {
		t.Errorf("published_at = %q，应回退 created_at", res.PublishedAt)
	}
	if strings.Join(res.SourcesOK, ",") != "github,gitee" {
		t.Errorf("sources_ok = %v", res.SourcesOK)
	}
	if strings.Join(res.SourcesChecked, ",") != "github,gitee" {
		t.Errorf("sources_checked = %v", res.SourcesChecked)
	}
}

func TestUpdateCheckFiltersPrerelease(t *testing.T) {
	gh := newListServer(t, http.StatusOK, []releaseFixture{
		{TagName: "v1.2.7", PublishedAt: "2026-01-01T00:00:00Z"},
		{TagName: "v1.2.8-002", PublishedAt: "2026-01-05T00:00:00Z", Body: "beta"},
	})
	gitee := newListServer(t, http.StatusOK, []releaseFixture{
		{TagName: "v1.2.7", CreatedAt: "2026-01-01T00:00:00Z"},
	})

	// 过滤预发布：候选只剩 v1.2.7，与本地相同。
	res, err := newChecker(gh.URL, gitee.URL).Check(context.Background(), "v1.2.7", false)
	if err != nil {
		t.Fatalf("Check 返回错误: %v", err)
	}
	if res.Status != StatusUpToDate || res.LatestVersion != "v1.2.7" {
		t.Errorf("includePrerelease=false 时 status=%q latest=%q，期望 up_to_date/v1.2.7", res.Status, res.LatestVersion)
	}

	// 包含预发布：v1.2.8-002 胜出。
	res, err = newChecker(gh.URL, gitee.URL).Check(context.Background(), "v1.2.7", true)
	if err != nil {
		t.Fatalf("Check 返回错误: %v", err)
	}
	if res.Status != StatusUpdateAvailable || res.LatestVersion != "v1.2.8-002" {
		t.Errorf("includePrerelease=true 时 status=%q latest=%q，期望 update_available/v1.2.8-002", res.Status, res.LatestVersion)
	}
}

func TestUpdateCheckLocalPrereleaseUsesFullVersion(t *testing.T) {
	gh := newListServer(t, http.StatusOK, []releaseFixture{
		{TagName: "v1.2.8", PublishedAt: "2026-01-05T00:00:00Z"},
	})
	gitee := newListServer(t, http.StatusOK, []releaseFixture{})

	// v1.2.8 > v1.2.8-001，应提示更新。
	res, err := newChecker(gh.URL, gitee.URL).Check(context.Background(), "v1.2.8-001", false)
	if err != nil {
		t.Fatalf("Check 返回错误: %v", err)
	}
	if res.Status != StatusUpdateAvailable {
		t.Errorf("本地 v1.2.8-001、发布 v1.2.8 时应提示更新，实际 status=%q", res.Status)
	}

	// 本地 v1.2.9-001 高于正式版 v1.2.8，不应提示降级。
	res, err = newChecker(gh.URL, gitee.URL).Check(context.Background(), "v1.2.9-001", false)
	if err != nil {
		t.Fatalf("Check 返回错误: %v", err)
	}
	if res.Status != StatusUpToDate {
		t.Errorf("本地 v1.2.9-001 不应提示降级，实际 status=%q", res.Status)
	}
}

func TestUpdateCheckOnlyPrereleasesWithFilterIsNoReleases(t *testing.T) {
	gh := newListServer(t, http.StatusOK, []releaseFixture{
		{TagName: "v1.2.8-001", PublishedAt: "2026-01-01T00:00:00Z"},
	})
	gitee := newListServer(t, http.StatusOK, []releaseFixture{
		{TagName: "v1.2.8-002", CreatedAt: "2026-01-02T00:00:00Z"},
	})

	res, err := newChecker(gh.URL, gitee.URL).Check(context.Background(), "v1.2.7", false)
	if err != nil {
		t.Fatalf("Check 返回错误: %v", err)
	}
	if res.Status != StatusNoReleases {
		t.Errorf("只有预发布且过滤时应为 no_releases，实际 %q", res.Status)
	}
	if len(res.SourcesOK) != 2 {
		t.Errorf("两个源均成功响应，sources_ok = %v", res.SourcesOK)
	}
}

func TestUpdateCheckAPIPrereleaseFlag(t *testing.T) {
	gh := newListServer(t, http.StatusOK, []releaseFixture{
		{TagName: "v1.2.8", PublishedAt: "2026-01-02T00:00:00Z", Prerelease: boolPtr(true)},
	})
	gitee := newListServer(t, http.StatusOK, []releaseFixture{})

	res, err := newChecker(gh.URL, gitee.URL).Check(context.Background(), "v1.2.7", false)
	if err != nil {
		t.Fatalf("Check 返回错误: %v", err)
	}
	if res.Status != StatusNoReleases {
		t.Errorf("API 标记 prerelease=true 的正式号应在稳定模式被过滤，实际 %q", res.Status)
	}

	res, err = newChecker(gh.URL, gitee.URL).Check(context.Background(), "v1.2.7", true)
	if err != nil {
		t.Fatalf("Check 返回错误: %v", err)
	}
	if res.Status != StatusUpdateAvailable || res.LatestVersion != "v1.2.8" {
		t.Errorf("includePrerelease=true 时应选中 v1.2.8，实际 status=%q latest=%q", res.Status, res.LatestVersion)
	}
}

func TestUpdateCheckDualSourceTakesHighest(t *testing.T) {
	gh := newListServer(t, http.StatusOK, []releaseFixture{
		{TagName: "v1.2.8-002", PublishedAt: "2026-01-02T00:00:00Z"},
	})
	gitee := newListServer(t, http.StatusOK, []releaseFixture{
		{TagName: "v1.2.8", CreatedAt: "2026-01-01T00:00:00Z"},
	})

	res, err := newChecker(gh.URL, gitee.URL).Check(context.Background(), "v1.2.7", true)
	if err != nil {
		t.Fatalf("Check 返回错误: %v", err)
	}
	if res.LatestVersion != "v1.2.8" {
		t.Errorf("正式版应高于同版本预发布，latest=%q", res.LatestVersion)
	}
	if res.ReleaseURL != downloadURL {
		t.Errorf("release_url = %q，期望 %q", res.ReleaseURL, downloadURL)
	}
}

func TestUpdateCheckEqualVersionPrefersNewerPublished(t *testing.T) {
	gh := newListServer(t, http.StatusOK, []releaseFixture{
		{TagName: "v1.2.8", PublishedAt: "2026-01-01T00:00:00Z", Body: "old"},
	})
	gitee := newListServer(t, http.StatusOK, []releaseFixture{
		{TagName: "v1.2.8", CreatedAt: "2026-01-05T00:00:00Z", Body: "new"},
	})

	res, err := newChecker(gh.URL, gitee.URL).Check(context.Background(), "v1.2.7", false)
	if err != nil {
		t.Fatalf("Check 返回错误: %v", err)
	}
	if res.ReleaseNotes != "new" {
		t.Errorf("release_notes = %q，期望取 published_at 较新的 gitee", res.ReleaseNotes)
	}
	if res.PublishedAt != "2026-01-05T00:00:00Z" {
		t.Errorf("published_at = %q", res.PublishedAt)
	}
}

func TestUpdateCheckNoReleases(t *testing.T) {
	gh := newListServer(t, http.StatusNotFound, nil)
	gitee := newListServer(t, http.StatusNotFound, nil)

	res, err := newChecker(gh.URL, gitee.URL).Check(context.Background(), "v1.2.7", false)
	if err != nil {
		t.Fatalf("Check 返回错误: %v", err)
	}
	if res.Status != StatusNoReleases {
		t.Errorf("status = %q，期望 %q", res.Status, StatusNoReleases)
	}
	if res.LatestVersion != "" {
		t.Errorf("latest_version = %q，期望空", res.LatestVersion)
	}
	if res.Assets == nil {
		t.Error("assets 应为空数组而不是 null")
	}
	if len(res.SourcesOK) != 0 {
		t.Errorf("sources_ok = %v，期望空", res.SourcesOK)
	}
}

func TestUpdateCheckEmptyListsAreNoReleases(t *testing.T) {
	gh := newListServer(t, http.StatusOK, []releaseFixture{})
	gitee := newListServer(t, http.StatusOK, []releaseFixture{})

	res, err := newChecker(gh.URL, gitee.URL).Check(context.Background(), "v1.2.7", false)
	if err != nil {
		t.Fatalf("Check 返回错误: %v", err)
	}
	if res.Status != StatusNoReleases {
		t.Errorf("status = %q，期望 no_releases", res.Status)
	}
	if strings.Join(res.SourcesOK, ",") != "github,gitee" {
		t.Errorf("空列表的源仍应计入 sources_ok，实际 %v", res.SourcesOK)
	}
}

func TestUpdateCheckBothSourcesFail(t *testing.T) {
	gh := newListServer(t, http.StatusInternalServerError, nil)
	gitee := newListServer(t, http.StatusBadGateway, nil)

	_, err := newChecker(gh.URL, gitee.URL).Check(context.Background(), "v1.2.7", false)
	if err == nil {
		t.Fatal("两个源都失败时应返回错误")
	}
	if !strings.Contains(err.Error(), "github") || !strings.Contains(err.Error(), "gitee") {
		t.Errorf("错误文案应包含两个源: %v", err)
	}
}

func TestUpdateCheckPartialSourceOK(t *testing.T) {
	gh := newListServer(t, http.StatusNotFound, nil)
	gitee := newListServer(t, http.StatusOK, []releaseFixture{
		{TagName: "v2.0.0", CreatedAt: "2026-02-01T00:00:00Z"},
	})

	res, err := newChecker(gh.URL, gitee.URL).Check(context.Background(), "v1.2.7", false)
	if err != nil {
		t.Fatalf("Check 返回错误: %v", err)
	}
	if res.Status != StatusUpdateAvailable {
		t.Errorf("status = %q", res.Status)
	}
	if strings.Join(res.SourcesOK, ",") != "gitee" {
		t.Errorf("sources_ok = %v，期望仅 gitee", res.SourcesOK)
	}
	if res.ReleaseURL != downloadURL {
		t.Errorf("release_url = %q，期望 %q", res.ReleaseURL, downloadURL)
	}
}

func TestUpdateCheckOneHardFailureOneOK(t *testing.T) {
	gh := newListServer(t, http.StatusOK, []releaseFixture{
		{TagName: "v1.2.8", PublishedAt: "2026-01-01T00:00:00Z"},
	})
	gitee := newListServer(t, http.StatusInternalServerError, nil)

	res, err := newChecker(gh.URL, gitee.URL).Check(context.Background(), "v1.2.7", false)
	if err != nil {
		t.Fatalf("Check 返回错误: %v", err)
	}
	if strings.Join(res.SourcesOK, ",") != "github" {
		t.Errorf("sources_ok = %v，期望仅 github", res.SourcesOK)
	}
}

func TestUpdateCheckDevBuildSkipsNetwork(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	for _, current := range []string{"", "dev", "unknown", "1.2.x", "v1.2.7-dirty"} {
		res, err := newChecker(srv.URL, srv.URL).Check(context.Background(), current, true)
		if err != nil {
			t.Fatalf("current=%q 时 Check 返回错误: %v", current, err)
		}
		if res.Status != StatusDevBuild {
			t.Errorf("current=%q 时 status = %q，期望 %q", current, res.Status, StatusDevBuild)
		}
		if res.CurrentVersion != current {
			t.Errorf("current_version = %q，期望原样返回 %q", res.CurrentVersion, current)
		}
		if len(res.Assets) != 0 || len(res.SourcesOK) != 0 {
			t.Errorf("current=%q 时应返回空 assets/sources_ok: %+v", current, res)
		}
	}
	if hits.Load() != 0 {
		t.Errorf("dev 版本不应发起网络请求，实际 %d 次", hits.Load())
	}
}

func TestUpdateCheckInvalidTagsAreSkipped(t *testing.T) {
	gh := newListServer(t, http.StatusOK, []releaseFixture{
		{TagName: "not-a-version"},
		{TagName: "v1.2.8", PublishedAt: "2026-01-02T00:00:00Z"},
	})
	gitee := newListServer(t, http.StatusOK, []releaseFixture{
		{TagName: "also-bad"},
	})

	res, err := newChecker(gh.URL, gitee.URL).Check(context.Background(), "v1.2.7", false)
	if err != nil {
		t.Fatalf("无法解析的 tag 应被跳过而不是报错: %v", err)
	}
	if res.Status != StatusUpdateAvailable || res.LatestVersion != "v1.2.8" {
		t.Errorf("status=%q latest=%q，期望 update_available/v1.2.8", res.Status, res.LatestVersion)
	}
	if strings.Join(res.SourcesOK, ",") != "github,gitee" {
		t.Errorf("sources_ok = %v", res.SourcesOK)
	}
}

func TestUpdateCheckAllInvalidTagsIsNoReleases(t *testing.T) {
	gh := newListServer(t, http.StatusOK, []releaseFixture{{TagName: "not-a-version"}})
	gitee := newListServer(t, http.StatusOK, []releaseFixture{{TagName: "also-bad"}})

	res, err := newChecker(gh.URL, gitee.URL).Check(context.Background(), "v1.2.7", false)
	if err != nil {
		t.Fatalf("Check 返回错误: %v", err)
	}
	if res.Status != StatusNoReleases {
		t.Errorf("全部 tag 无效时应为 no_releases，实际 %q", res.Status)
	}
}

func TestUpdateCheckSendsHeaders(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Accept"); got != "application/vnd.github+json" {
			t.Errorf("Accept = %q", got)
		}
		if got := r.Header.Get("User-Agent"); got != "autobackup" {
			t.Errorf("User-Agent = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
	}))
	t.Cleanup(gh.Close)
	gitee := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("User-Agent"); got != "autobackup" {
			t.Errorf("User-Agent = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
	}))
	t.Cleanup(gitee.Close)

	if _, err := newChecker(gh.URL, gitee.URL).Check(context.Background(), "v1.2.7", false); err != nil {
		t.Fatalf("Check 返回错误: %v", err)
	}
}

func TestUpdatePackageEndpointsInjectable(t *testing.T) {
	gh := newListServer(t, http.StatusOK, []releaseFixture{{TagName: "v1.2.8"}})
	gitee := newListServer(t, http.StatusOK, []releaseFixture{{TagName: "v1.2.8"}})

	oldGitHub, oldGitee := githubEndpoint, giteeEndpoint
	githubEndpoint, giteeEndpoint = gh.URL, gitee.URL
	t.Cleanup(func() { githubEndpoint, giteeEndpoint = oldGitHub, oldGitee })

	res, err := Check(context.Background(), "v1.2.7", false)
	if err != nil {
		t.Fatalf("Check 返回错误: %v", err)
	}
	if res.Status != StatusUpdateAvailable {
		t.Errorf("status = %q", res.Status)
	}
}
