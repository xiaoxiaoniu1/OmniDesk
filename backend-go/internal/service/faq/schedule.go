package faq

import (
	"context"
	"fmt"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
)

func (s *Service) refreshLoop(interval time.Duration) {
	defer s.wg.Done()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if err := s.RefreshIndexIfChanged(s.lifetime, false); err != nil && s.lifetime.Err() == nil {
				logger.L().Warn("FAQ 索引巡检失败")
			}
		case <-s.lifetime.Done():
			return
		}
	}
}

// ScheduleHandlers 返回 FAQ 模块供动态定时任务系统统一注册的内置任务脚本。
func (s *Service) ScheduleHandlers() []port.ScheduleHandler {
	return []port.ScheduleHandler{
		&indexRefreshScheduleHandler{svc: s},
		&queryLogCleanupScheduleHandler{svc: s},
	}
}

type indexRefreshScheduleHandler struct {
	svc *Service
}

func (h *indexRefreshScheduleHandler) ScriptCode() string  { return "faq_index_refresh" }
func (h *indexRefreshScheduleHandler) DisplayName() string { return "FAQ 内存索引版本巡检" }
func (h *indexRefreshScheduleHandler) DefaultCron() string { return "*/1 * * * *" }
func (h *indexRefreshScheduleHandler) DefaultDescription() string {
	return "巡检 faq_index_state 版本号并在变更时热切换 Bleve CJK 内存快照"
}

func (h *indexRefreshScheduleHandler) Execute(ctx context.Context) (string, error) {
	if err := h.svc.RefreshIndexIfChanged(ctx, false); err != nil {
		return "", err
	}
	return fmt.Sprintf("version=%d", h.svc.Version()), nil
}

type queryLogCleanupScheduleHandler struct {
	svc *Service
}

func (h *queryLogCleanupScheduleHandler) ScriptCode() string  { return "faq_query_log_cleanup" }
func (h *queryLogCleanupScheduleHandler) DisplayName() string { return "FAQ 查询日志过期清理" }
func (h *queryLogCleanupScheduleHandler) DefaultCron() string { return "0 * * * *" }
func (h *queryLogCleanupScheduleHandler) DefaultDescription() string {
	return "按保留期分批清理过期 FAQ 查询日志"
}

func (h *queryLogCleanupScheduleHandler) Execute(ctx context.Context) (string, error) {
	removed, err := h.svc.PurgeExpiredQueryLogs(ctx)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("deleted=%d", removed), nil
}
