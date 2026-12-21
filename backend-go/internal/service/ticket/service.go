package ticket

import (
	"errors"
	"strings"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/kodo"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	timeLayout = "2006-01-02 15:04:05"

	CancelReasonUser          = "user_cancelled"
	CancelReasonAgentRollback = "agent_rollback"
	CancelActorAgentRollback  = "agent_rollback"
)

// Service 实现 8 场景客服工单状态机、附件归属核验、10 分钟业务防重、乐观锁并发控制与管理台接口。
type Service struct {
	db         *gorm.DB
	cfg        config.TicketConfig
	kodoSigner *kodo.Signer
}

// NewService 构造工单核心服务实例。
func NewService(db *gorm.DB, cfg config.TicketConfig, kodoSigner *kodo.Signer) *Service {
	if cfg.DedupWindowMinutes == 0 {
		cfg.DedupWindowMinutes = 10
	}
	if cfg.StatusQueryLimit <= 0 {
		cfg.StatusQueryLimit = 5
	}
	if kodoSigner == nil {
		kodoSigner = kodo.NewSigner(config.KodoConfig{})
	}
	return &Service{
		db:         db,
		cfg:        cfg,
		kodoSigner: kodoSigner,
	}
}

var errVersionConflict = errors.New("工单版本冲突")

// 事务失败（含提交失败）时不返回未提交的业务结果。
func inTransaction[T any](db *gorm.DB, run func(*gorm.DB) (*T, error)) (*T, error) {
	var result *T
	err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		result, err = run(tx)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func lockedOrder(tx *gorm.DB, id int64, ticketNo string) (*model.WorkOrder, error) {
	query := tx.Clauses(clause.Locking{Strength: "UPDATE"})
	if id > 0 {
		query = query.Where("id = ?", id)
	} else {
		query = query.Where("ticket_no = ?", strings.TrimSpace(ticketNo))
	}
	var order model.WorkOrder
	if err := query.Take(&order).Error; err != nil {
		return nil, err
	}
	return &order, nil
}

// 调用方先在锁定的快照上验证流转，再由此处统一比较版本、写入变更和审计事件。
func changeOrder(tx *gorm.DB, order *model.WorkOrder, updates map[string]any, event model.WorkOrderEvent) error {
	updates["version"] = order.Version + 1
	updates["updated_at"] = event.CreatedAt
	result := tx.Model(&model.WorkOrder{}).
		Where("id = ? AND version = ? AND status = ?", order.ID, order.Version, order.Status).
		Updates(updates)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errVersionConflict
	}
	return recordEvent(tx, order.ID, event)
}

func recordEvent(tx *gorm.DB, id int64, event model.WorkOrderEvent) error {
	event.EventID = ids.NewID()
	event.WorkOrderID = id
	event.Note = clipRunes(event.Note, 1000)
	return tx.Create(&event).Error
}

func sourceMessage(raw string) *string {
	id := strings.TrimSpace(raw)
	if id == "" {
		return nil
	}
	return &id
}
