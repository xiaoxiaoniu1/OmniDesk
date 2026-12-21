package im

import (
	"sync"

	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/kodo"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
	"gorm.io/gorm"
)

// ChatService 承载大会话、小会话、消息收发、FAQ 直选、备注、历史同步、已读游标与评价反馈（实现 ws.CommandHandler）。
type ChatService struct {
	cfg    *config.Config
	db     *gorm.DB
	rdb    *redis.Client
	signer *kodo.Signer

	depMu sync.RWMutex
	ports chatPorts
}

// 注入时整体取快照，调用端口前释放锁，允许回调重入。
type chatPorts struct {
	sysCfg       port.SysConfigReader
	faqPort      port.FAQPort
	outboxPub    port.OutboxPublisher
	realtimePort port.RealtimePort
	evalRecorder port.EvalTraceRecorder
}

var _ ws.CommandHandler = (*ChatService)(nil)

// NewChatService 创建 IM 核心聊天与会话服务。
func NewChatService(
	cfg *config.Config,
	db *gorm.DB,
	rdb *redis.Client,
	signer *kodo.Signer,
	sysCfg port.SysConfigReader,
	faqPort port.FAQPort,
	outboxPub port.OutboxPublisher,
	realtimePort port.RealtimePort,
	evalRecorder port.EvalTraceRecorder,
) *ChatService {

	return &ChatService{
		cfg: cfg, db: db, rdb: rdb, signer: signerOrDefault(cfg, signer),
		ports: chatPorts{
			sysCfg: sysCfg, faqPort: faqPort, outboxPub: outboxPub,
			realtimePort: realtimePort, evalRecorder: evalRecorder,
		},
	}
}

func (s *ChatService) SetOutboxPublisher(pub port.OutboxPublisher) {
	s.depMu.Lock()
	s.ports.outboxPub = pub
	s.depMu.Unlock()
}

func (s *ChatService) SetRealtimePort(rt port.RealtimePort) {
	s.depMu.Lock()
	s.ports.realtimePort = rt
	s.depMu.Unlock()
}

func (s *ChatService) SetEvalTraceRecorder(rec port.EvalTraceRecorder) {
	s.depMu.Lock()
	s.ports.evalRecorder = rec
	s.depMu.Unlock()
}

func (s *ChatService) SetFAQPort(fp port.FAQPort) {
	s.depMu.Lock()
	s.ports.faqPort = fp
	s.depMu.Unlock()
}

func (s *ChatService) SetSysConfigReader(sc port.SysConfigReader) {
	s.depMu.Lock()
	s.ports.sysCfg = sc
	s.depMu.Unlock()
}

func (s *ChatService) deps() chatPorts {
	s.depMu.RLock()
	defer s.depMu.RUnlock()
	return s.ports
}

func (s *ChatService) messageMaxLength() int {
	if s.cfg != nil && s.cfg.IM.MessageMaxLength > 0 {
		return s.cfg.IM.MessageMaxLength
	}
	return 4000
}

func (s *ChatService) noteMaxLength() int {
	if s.cfg != nil && s.cfg.IM.NoteMaxLength > 0 {
		return s.cfg.IM.NoteMaxLength
	}
	return 2000
}

func (s *ChatService) historyPageSize() int {
	if s.cfg != nil && s.cfg.IM.HistoryPageSize > 0 {
		return s.cfg.IM.HistoryPageSize
	}
	return 50
}

func (s *ChatService) faqSuggestionsLimit() int {
	if s.cfg != nil && s.cfg.IM.FAQSuggestionsLimit > 0 {
		return s.cfg.IM.FAQSuggestionsLimit
	}
	return 8
}

func (s *ChatService) clampLimit(limit int) int {
	if limit <= 0 {
		limit = s.historyPageSize()
	}
	if limit > 100 {
		limit = 100
	}
	return limit
}
