package handler

import (
	"net/http"

	"github.com/iflyelf/upgrade_mgr/internal/pkg/httpx"
	"github.com/iflyelf/upgrade_mgr/internal/svc"
)

// ServerUpdateStatus 返回服务端自升级状态（管理员）。
func ServerUpdateStatus(s *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s == nil || s.ServerUpdater == nil {
			httpx.OK(w, map[string]any{"enabled": false, "current_version": ""})
			return
		}
		httpx.OK(w, s.ServerUpdater.Status())
	}
}

// ServerUpdateCheck 立即触发一次检查（superadmin；可能触发重启，慎用）。
func ServerUpdateCheck(s *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s == nil || s.ServerUpdater == nil {
			httpx.Fail(w, http.StatusBadRequest, "服务端自升级未初始化")
			return
		}
		// superadmin 手动检查视为显式重试：清除上次失败版本的 24 小时冷却。
		s.ServerUpdater.ClearFailure()
		pending, err := s.ServerUpdater.CheckOnce(r.Context())
		if err != nil {
			httpx.FailErr(w, http.StatusBadRequest, err)
			return
		}
		httpx.OK(w, map[string]any{
			"pending": pending,
			"status":  s.ServerUpdater.Status(),
		})
	}
}
