package ticket

import (
	"context"
	"errors"
	"strings"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"gorm.io/gorm"
)

type orderFilters struct {
	Domain    Domain
	SceneCode SceneCode
	Status    Status
}

// 客户工具允许显式传 all，管理台以空字符串表示全部。
func parseFilters(domain, scene, status string, customer bool) (orderFilters, error) {
	var f orderFilters
	value := func(raw string) string {
		raw = strings.TrimSpace(raw)
		if customer && strings.EqualFold(raw, "all") {
			return ""
		}
		return raw
	}
	invalid := func(name, raw string) error {
		if !customer {
			name += "筛选值"
		} else if name == "场景" {
			name += "编码"
		}
		return errcode.IllegalParam("不支持的工单" + name + "：" + raw)
	}
	if raw := value(domain); raw != "" {
		d, ok := ParseDomain(raw)
		if !ok {
			return f, invalid("域", raw)
		}
		f.Domain = d
	}
	if raw := value(scene); raw != "" {
		m, ok := ParseScene(raw)
		if !ok {
			return f, invalid("场景", raw)
		}
		f.SceneCode = m.Code
	}
	if raw := value(status); raw != "" {
		st, ok := ParseStatusFilter(raw)
		if !ok {
			return f, invalid("状态", raw)
		}
		f.Status = st
	}
	return f, nil
}

func (f orderFilters) query(db *gorm.DB) *gorm.DB {
	return db.Model(&model.WorkOrder{}).Where(&model.WorkOrder{
		Domain:    string(f.Domain),
		SceneCode: string(f.SceneCode),
		Status:    string(f.Status),
	})
}

// QueryCustomerOrders 供客户或 Agent 工具按条件查询本人近期脱敏工单状态。
func (s *Service) QueryCustomerOrders(ctx context.Context, customerID, domainRaw, sceneCodeRaw, statusRaw string, workOrderID int64, ticketNo string, limit int) ([]SummaryItem, error) {
	if strings.TrimSpace(customerID) == "" {
		return nil, errcode.Unauthorized("无法识别当前登录客户身份")
	}

	filters, err := parseFilters(domainRaw, sceneCodeRaw, statusRaw, true)
	if err != nil {
		return nil, err
	}
	q := filters.query(s.db.WithContext(ctx)).
		Where("customer_id = ?", customerID).
		Omit("payload_json", "attachment_ids_json")
	if workOrderID > 0 {
		q = q.Where("id = ?", workOrderID)
	}
	if no := strings.TrimSpace(ticketNo); no != "" {
		q = q.Where("ticket_no = ?", no)
	}
	if limit <= 0 || limit > 20 {
		limit = s.cfg.StatusQueryLimit
	}

	var rows []model.WorkOrder
	if err := q.Order("created_at DESC, id DESC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	items := make([]SummaryItem, 0, len(rows))
	for i := range rows {
		items = append(items, *toSummaryItem(&rows[i]))
	}
	return items, nil
}

// ListAdminOrders 对应 GET /api/admin/tickets 分页查询与状态聚合。
func (s *Service) ListAdminOrders(ctx context.Context, domainRaw, sceneCodeRaw, statusRaw, keyword string, page, pageSize int) (*AdminWorkOrderPageResponse, error) {
	filters, err := parseFilters(domainRaw, sceneCodeRaw, statusRaw, false)
	if err != nil {
		return nil, err
	}
	page = min(max(page, 1), 100000)
	if pageSize < 1 {
		pageSize = 15
	}
	pageSize = min(pageSize, 100)
	db := s.db.WithContext(ctx)
	q := filters.query(db).Omit("payload_json", "attachment_ids_json")
	if kw := strings.TrimSpace(keyword); kw != "" {
		like := "%" + kw + "%"
		q = q.Where("(ticket_no LIKE ? OR customer_id LIKE ? OR title_summary LIKE ? OR module_name LIKE ?)",
			like, like, like, like)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, err
	}
	var rows []model.WorkOrder
	if total > 0 {
		err := q.Order("updated_at DESC, id DESC").
			Offset((page - 1) * pageSize).Limit(pageSize).Find(&rows).Error
		if err != nil {
			return nil, err
		}
	}
	counts, err := statusCounts(db, filters.Domain)
	if err != nil {
		return nil, err
	}
	items := make([]AdminWorkOrderPageItem, len(rows))
	for i := range rows {
		items[i] = pageItem(&rows[i])
	}
	return &AdminWorkOrderPageResponse{
		Items:        items,
		Total:        total,
		Page:         page,
		PageSize:     pageSize,
		StatusCounts: counts,
	}, nil
}

// 顶部统计仅按业务域聚合，不受列表的关键词、场景、状态或分页影响。
func statusCounts(db *gorm.DB, domain Domain) (map[string]int64, error) {
	var rows []struct {
		Status string
		Cnt    int64
	}
	q := orderFilters{Domain: domain}.query(db)
	if err := q.Select("status, COUNT(*) AS cnt").Group("status").Scan(&rows).Error; err != nil {
		return nil, err
	}
	counts := map[string]int64{
		string(StatusSubmitted):  0,
		string(StatusProcessing): 0,
		string(StatusCompleted):  0,
		string(StatusClosed):     0,
		string(StatusCancelled):  0,
	}
	for _, row := range rows {
		if _, ok := counts[row.Status]; ok {
			counts[row.Status] = row.Cnt
		}
	}
	return counts, nil
}

func pageItem(po *model.WorkOrder) AdminWorkOrderPageItem {
	st := StatusFromDB(po.Status)
	return AdminWorkOrderPageItem{
		WorkOrderID:           po.ID,
		TicketNo:              po.TicketNo,
		CustomerID:            po.CustomerID,
		ConversationID:        po.ConversationID,
		Domain:                po.Domain,
		SceneCode:             po.SceneCode,
		SceneName:             po.SceneName,
		TitleSummary:          po.TitleSummary,
		ModuleName:            po.ModuleName,
		Status:                string(st),
		StatusName:            st.DisplayName(),
		Progress:              po.Progress,
		AssignedStaffID:       po.AssignedStaffID,
		UnreadCustomerUpdates: po.UnreadCustomerUpdates,
		CreatedAt:             po.CreatedAt,
		UpdatedAt:             po.UpdatedAt,
		FinishedAt:            po.FinishedAt,
	}
}

// FindForReconcileByKey 先按建单幂等键对账，找不到时回退到原消息和场景。
func (s *Service) FindForReconcileByKey(ctx context.Context, idempotencyKey, customerID, sourceMessageID, sceneCode string) (*ReconcileView, error) {
	db := s.db.WithContext(ctx)
	if key := strings.TrimSpace(idempotencyKey); key != "" {
		q := db.Where("idempotency_key = ?", key)
		if customerID != "" {
			q = q.Where("customer_id = ?", customerID)
		}
		if view, err := reconcile(q); err != nil || view != nil {
			return view, err
		}
	}
	if customerID == "" || sourceMessageID == "" || sceneCode == "" {
		return nil, nil
	}
	if scene, ok := ParseScene(sceneCode); ok {
		sceneCode = string(scene.Code)
	}
	q := db.Where("customer_id = ? AND source_message_id = ? AND scene_code = ?", customerID, sourceMessageID, sceneCode)
	return reconcile(q.Order("id DESC"))
}

func (s *Service) FindForReconcileByID(ctx context.Context, customerID string, workOrderID int64) (*ReconcileView, error) {
	if strings.TrimSpace(customerID) == "" || workOrderID <= 0 {
		return nil, nil
	}
	return reconcile(s.db.WithContext(ctx).Where("id = ? AND customer_id = ?", workOrderID, customerID))
}

func reconcile(q *gorm.DB) (*ReconcileView, error) {
	var po model.WorkOrder
	err := q.Select("id", "ticket_no", "scene_code", "status", "title_summary").Take(&po).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &ReconcileView{
		WorkOrderID:  po.ID,
		TicketNo:     po.TicketNo,
		SceneCode:    po.SceneCode,
		Status:       po.Status,
		TitleSummary: po.TitleSummary,
	}, nil
}

func toSummaryItem(po *model.WorkOrder) *SummaryItem {
	if po == nil {
		return nil
	}
	st := StatusFromDB(po.Status)
	finishedAt := ""
	if po.FinishedAt != nil {
		finishedAt = po.FinishedAt.Format(timeLayout)
	}
	return &SummaryItem{
		WorkOrderID:  po.ID,
		TicketNo:     po.TicketNo,
		Domain:       po.Domain,
		SceneCode:    po.SceneCode,
		SceneName:    po.SceneName,
		TitleSummary: po.TitleSummary,
		ModuleName:   po.ModuleName,
		Status:       st.ProtocolCode(),
		StatusName:   st.DisplayName(),
		Progress:     po.Progress,
		Result:       po.Result,
		CreatedAt:    po.CreatedAt.Format(timeLayout),
		UpdatedAt:    po.UpdatedAt.Format(timeLayout),
		FinishedAt:   finishedAt,
	}
}
