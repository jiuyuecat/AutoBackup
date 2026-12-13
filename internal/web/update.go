package web

import (
	"context"
	"net/http"

	"autobackup/internal/config"
	"autobackup/internal/update"
	"autobackup/internal/version"
)

// checkUpdate 是本包对 update.Check 的间接引用，测试可替换以避免真实外网请求。
var checkUpdate func(context.Context, string, bool) (update.Result, error) = update.Check

// handleUpdateCheck 处理 GET /api/update/check：查询 GitHub 与 Gitee 的最新
// 发布，比较本地版本后返回结构化结果。网络不可用时返回 503，前端据此显示
// “检查失败”，不会影响其他 API。
//
// includePrerelease 来自设置 update.prerelease；读取设置失败时按默认的
// false 处理并记录日志，保证检查更新本身仍然可用。
func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, r, "GET, HEAD")
		return
	}

	includePrerelease := false
	if s.store != nil {
		settings, err := s.store.GetSettings(r.Context())
		if err != nil {
			logWebError("读取更新设置失败", err)
		} else {
			includePrerelease = settings[config.SettingUpdatePrerelease] == "true"
		}
	}

	result, err := checkUpdate(r.Context(), version.Version, includePrerelease)
	if err != nil {
		logWebError("检查更新失败", err)
		writeError(w, r, http.StatusServiceUnavailable, "检查更新失败，请检查网络连接")
		return
	}
	writeJSON(w, r, http.StatusOK, result)
}
