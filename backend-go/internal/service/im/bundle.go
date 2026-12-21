package im

import (
	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/kodo"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"gorm.io/gorm"
)

// Bundle 聚合 IM 领域全部服务与后台 Worker，方便上层一键装配，也完全支持按单个构造函数独立初始化。
type Bundle struct {
	Tickets     *TicketService
	Chat        *ChatService
	Handoff     *HandoffService
	Staff       *StaffService
	Consult     *ConsultService
	Attachment  *AttachmentService
	Assign      *AssignWorker
	Maintenance []port.ScheduleHandler
}

// NewBundle 一键装配 IM 领域全部服务与调度任务。
func NewBundle(
	cfg *config.Config,
	db *gorm.DB,
	rdb *redis.Client,
	signer *kodo.Signer,
	verifier port.AuthVerifier,
	sysCfg port.SysConfigReader,
	faqPort port.FAQPort,
	outboxPub port.OutboxPublisher,
	realtimePort port.RealtimePort,
	evalRecorder port.EvalTraceRecorder,
) *Bundle {
	signer = signerOrDefault(cfg, signer)
	tickets := NewTicketService(cfg, rdb, verifier)
	chat := NewChatService(cfg, db, rdb, signer, sysCfg, faqPort, outboxPub, realtimePort, evalRecorder)
	handoff := NewHandoffService(cfg, db, chat)
	staff := NewStaffService(db, rdb, realtimePort)
	consult := NewConsultService(db)
	attachment := NewAttachmentService(cfg, db, signer, chat)
	assign := NewAssignWorker(cfg, db, staff, handoff)
	maint := MaintenanceHandlers(cfg, db, attachment, assign)

	return &Bundle{
		Tickets:     tickets,
		Chat:        chat,
		Handoff:     handoff,
		Staff:       staff,
		Consult:     consult,
		Attachment:  attachment,
		Assign:      assign,
		Maintenance: maint,
	}
}
