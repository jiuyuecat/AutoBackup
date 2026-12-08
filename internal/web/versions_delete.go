package web

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/retention"
	"autobackup/internal/config"
)

// taskVersionDelete 处理 POST /api/tasks/{id}/versions/{vid}/delete。
//
// 只支持增量任务：全量版本是目标目录中的 zip 文件，删除必须走任务自己的
// 清理策略，不能通过索引库接口完成。删除语义复用 retention.DeleteVersion，
// 最新版本返回 409，版本不存在返回 404。
func (s *Server) taskVersionDelete(w http.ResponseWriter, r *http.Request, id, vid string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, r, "POST")
		return
	}
	if s.store == nil {
		s.storeUnavailable(w, r)
		return
	}
	if s.restore == nil {
		s.restoreUnavailable(w, r)
		return
	}

	task, err := s.store.GetTask(r.Context(), id)
	if err != nil {
		s.writeStoreError(w, r, err, fmt.Sprintf("任务 %q 不存在", id))
		return
	}
	if task.Type != config.TaskTypeIncremental {
		writeError(w, r, http.StatusBadRequest,
			fmt.Sprintf("任务 %s 的类型是 %q，只有增量任务支持删除版本", task.ID, task.Type))
		return
	}

	versionID, err := strconv.ParseInt(strings.TrimSpace(vid), 10, 64)
	if err != nil || versionID <= 0 {
		writeError(w, r, http.StatusBadRequest, "版本 ID 必须是正整数")
		return
	}

	dataDir := strings.TrimSpace(s.restore.DataDir())
	if dataDir == "" {
		writeError(w, r, http.StatusServiceUnavailable, "恢复管理器未配置数据目录")
		return
	}
	dbPath := filepath.Join(dataDir, "index", task.ID+".db")
	if _, err := os.Stat(dbPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			writeError(w, r, http.StatusNotFound, fmt.Sprintf("版本 %d 不存在", versionID))
			return
		}
		writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("检查索引库失败: %v", err))
		return
	}

	db, err := index.Open(dbPath)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("打开索引库失败: %v", err))
		return
	}
	defer func() { _ = db.Close() }()

	_, err = retention.DeleteVersion(r.Context(), db, task, task.TargetPath, versionID, nil, time.Now)
	if err != nil {
		switch {
		case errors.Is(err, retention.ErrLatestVersion):
			writeError(w, r, http.StatusConflict, err.Error())
		case errors.Is(err, index.ErrNotFound):
			writeError(w, r, http.StatusNotFound, fmt.Sprintf("版本 %d 不存在", versionID))
		default:
			writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("删除版本失败: %v", err))
		}
		return
	}

	writeJSON(w, r, http.StatusOK, okBody{OK: true})
}
