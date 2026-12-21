package grpcserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	toolv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/tool/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/agentgov"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/ticket"
	"go.uber.org/zap"
	"google.golang.org/grpc"
)

// ToolServer 将工具请求交给 Go 领域服务，写操作经 agentgov 判定是否允许执行。
type ToolServer struct {
	toolv1.UnimplementedBusinessToolServiceServer
	ticketSvc   *ticket.Service
	agentGov    *agentgov.Service
	handoffPort port.IMHandoffPort
}

func NewToolServer(ticketSvc *ticket.Service, agentGov *agentgov.Service, handoffPort port.IMHandoffPort) *ToolServer {
	return &ToolServer{ticketSvc: ticketSvc, agentGov: agentGov, handoffPort: handoffPort}
}

func (s *ToolServer) Register(registrar grpc.ServiceRegistrar) {
	toolv1.RegisterBusinessToolServiceServer(registrar, s)
}

func NewGRPCServer(toolSrv *ToolServer, opts ...grpc.ServerOption) *grpc.Server {
	srv := grpc.NewServer(opts...)
	if toolSrv != nil {
		toolSrv.Register(srv)
	}
	return srv
}

func (s *ToolServer) begin(ctx context.Context, op *toolv1.ToolOperationContext, in agentgov.BeginOperationInput) (*agentgov.OperationAdmission, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.agentGov == nil || strings.TrimSpace(op.GetOperationId()) == "" {
		return &agentgov.OperationAdmission{Decision: agentgov.DecisionExecute}, nil
	}
	in.OperationID = op.GetOperationId()
	in.TaskID = op.GetAgentTaskId()
	in.ConversationID = op.GetConversationId()
	in.SessionID = op.GetSessionId()
	in.CustomerID = op.GetCustomerId()
	in.GenerationID = op.GetGenerationId()
	in.SourceMessageID = op.GetSourceMessageId()
	in.StepNo = int(op.GetStepNo())
	in.ToolName = cmp.Or(strings.TrimSpace(op.GetToolName()), in.ToolName)
	return s.agentGov.BeginOperation(ctx, in)
}

// 业务副作用可能已经提交。即使 RPC 被取消，也给终态回写留出有限时间。
// 回写失败时由对账任务核实，保留本次工具的真实结果。
func (s *ToolServer) persist(ctx context.Context, id string, write func(context.Context) error) {
	if id == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := write(ctx); err != nil {
		logger.L().Error("persist tool operation failed",
			zap.String("operationDigest", agentgov.DigestHex(id)),
			zap.String("errorType", fmt.Sprintf("%T", err)),
		)
	}
}

const ticketUnavailable = `{"ok":false,"error":"ticket service unavailable"}`

func unavailableWorkOrder() *toolv1.WorkOrderToolResponse {
	return &toolv1.WorkOrderToolResponse{
		Status:      "INTERNAL_ERROR",
		ErrorCode:   "TICKET_SERVICE_UNAVAILABLE",
		Observation: ticketUnavailable,
	}
}

func (s *ToolServer) CreateWorkOrder(ctx context.Context, req *toolv1.CreateWorkOrderToolRequest) (*toolv1.WorkOrderToolResponse, error) {
	if s.ticketSvc == nil {
		return unavailableWorkOrder(), nil
	}
	payload, err := decodePayloadJSON(req.GetPayloadJson())
	if err != nil {
		return &toolv1.WorkOrderToolResponse{
			Status:      "VALIDATION_ERROR",
			ErrorCode:   "INVALID_PAYLOAD_JSON",
			Observation: `{"ok":false,"status":"VALIDATION_ERROR","error_code":"INVALID_PAYLOAD_JSON","message":"payload_json 不是合法的 JSON 对象"}`,
		}, nil
	}

	op := req.GetCtx()
	in := createOperation(req, payload)
	id, early, err := s.beginWorkOrder(ctx, op, in)
	if err != nil || early != nil {
		return early, err
	}
	res, err := s.ticketSvc.CreateOrUpdate(ctx, actorFor(op), req.GetSceneCode(), payload)
	if err != nil {
		return nil, s.executionError(ctx, id, err)
	}
	return s.finishWorkOrder(ctx, id, res, cachedWorkOrderEnvelope{
		OK: res.OK, Status: res.Status, ErrorCode: res.ErrorCode, WorkOrder: res.WorkOrder,
	})
}

// UseNumber 保留大整数工单号。只接受单个对象，不允许尾随其他 JSON 值。
func decodePayloadJSON(raw string) (map[string]any, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return make(map[string]any), nil
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	if out == nil || dec.InputOffset() != int64(len(raw)) {
		return nil, errors.New("payload must be a single JSON object")
	}
	return out, nil
}

func createOperation(req *toolv1.CreateWorkOrderToolRequest, payload map[string]any) agentgov.BeginOperationInput {
	workOrderID, update := payload["work_order_id"]
	scene, valid := ticket.ParseScene(req.GetSceneCode())
	if scene.Code == ticket.SceneBugGeneral {
		fillBugFields(req, payload, update)
	}
	in := agentgov.BeginOperationInput{
		ToolName:         agentgov.ToolWorkOrderCreate,
		OperationKind:    agentgov.KindWorkOrderCreate,
		SideEffectLevel:  agentgov.SideEffectIrreversible,
		ArgumentsDigest:  agentgov.DigestHex(req.GetSceneCode() + "|" + req.GetPayloadJson()),
		ArgumentsSummary: fmt.Sprintf("scene=%s update=%t", strings.TrimSpace(req.GetSceneCode()), update),
	}
	if update {
		in.OperationKind = agentgov.KindWorkOrderUpdate
		in.BusinessKey = fmt.Sprintf("wo:%v", workOrderID)
		return in
	}
	if !valid {
		return in
	}
	if scene.Code == ticket.SceneBugGeneral {
		in.SideEffectLevel = agentgov.SideEffectReversible
	}
	op := req.GetCtx()
	prefix := strings.TrimSpace(op.GetGenerationId())
	if prefix == "" {
		prefix = op.GetCustomerId() + ":" + op.GetSourceMessageId()
	}
	in.BusinessKey = prefix + ":" + string(scene.Code)
	return in
}

// 仅补充缺省字段，增量更新不隐式修改工单标题。
func fillBugFields(req *toolv1.CreateWorkOrderToolRequest, payload map[string]any, update bool) {
	title := strings.TrimSpace(req.GetTitleSummary())
	if _, ok := payload["ticket_title"]; !ok && !update && title != "" {
		payload["ticket_title"] = title
	}
	module := strings.TrimSpace(req.GetModuleName())
	if _, ok := payload["module_name"]; !ok && module != "" {
		payload["module_name"] = module
	}
	if _, ok := payload["original_image_list"]; !ok && len(req.GetAttachmentIds()) > 0 {
		payload["original_image_list"] = req.GetAttachmentIds()
	}
}

func (s *ToolServer) CancelWorkOrder(ctx context.Context, req *toolv1.CancelWorkOrderToolRequest) (*toolv1.WorkOrderToolResponse, error) {
	if s.ticketSvc == nil {
		return unavailableWorkOrder(), nil
	}
	op := req.GetCtx()
	no := strings.TrimSpace(req.GetTicketNo())
	key := fmt.Sprintf("wo:%d:%s", req.GetWorkOrderId(), no)
	id, early, err := s.beginWorkOrder(ctx, op, agentgov.BeginOperationInput{
		ToolName:         agentgov.ToolWorkOrderCancel,
		OperationKind:    agentgov.KindWorkOrderCancel,
		SideEffectLevel:  agentgov.SideEffectIrreversible,
		ArgumentsDigest:  agentgov.DigestHex(key),
		ArgumentsSummary: fmt.Sprintf("workOrderId=%d ticketNo=%s", req.GetWorkOrderId(), no),
		BusinessKey:      key,
	})
	if err != nil || early != nil {
		return early, err
	}
	res, err := s.ticketSvc.Cancel(ctx, actorFor(op), "", req.GetWorkOrderId(), req.GetTicketNo(), req.GetReason())
	if err != nil {
		return nil, s.executionError(ctx, id, err)
	}
	return s.finishWorkOrder(ctx, id, res, cachedWorkOrderEnvelope{
		OK: res.OK, Status: res.Status, ErrorCode: res.ErrorCode, WorkOrder: res.WorkOrder,
	})
}

func actorFor(op *toolv1.ToolOperationContext) ticket.ActorContext {
	return ticket.ActorContext{
		CustomerID:      op.GetCustomerId(),
		ConversationID:  op.GetConversationId(),
		SessionID:       op.GetSessionId(),
		GenerationID:    op.GetGenerationId(),
		SourceMessageID: op.GetSourceMessageId(),
	}
}

func (s *ToolServer) beginWorkOrder(ctx context.Context, op *toolv1.ToolOperationContext, in agentgov.BeginOperationInput) (string, *toolv1.WorkOrderToolResponse, error) {
	adm, err := s.begin(ctx, op, in)
	if err != nil {
		return "", nil, err
	}
	switch adm.Decision {
	case agentgov.DecisionExecute:
		return adm.OperationID, nil, nil
	case agentgov.DecisionReplay:
		return "", replayWorkOrderResponse(adm.Existing), nil
	default:
		obs := `{"ok":false,"status":"PENDING_RECONCILE","message":"同一操作正在执行或待对账核实，请勿重复提交"}`
		if in.OperationKind == agentgov.KindWorkOrderCancel {
			obs = `{"ok":false,"status":"PENDING_RECONCILE","message":"同一取消操作正在执行或待核实"}`
		}
		return "", &toolv1.WorkOrderToolResponse{Status: "PENDING_RECONCILE", ErrorCode: "OPERATION_PENDING_RECONCILE", Observation: obs}, nil
	}
}

func (s *ToolServer) executionError(ctx context.Context, id string, err error) error {
	s.persist(ctx, id, func(ctx context.Context) error {
		return s.agentGov.MarkOperationUnknown(ctx, id, "DB_EXECUTION_ERROR", err.Error())
	})
	return err
}

type cachedWorkOrderEnvelope struct {
	OK          bool                `json:"ok"`
	Status      string              `json:"status"`
	ErrorCode   string              `json:"errorCode,omitempty"`
	Observation string              `json:"observation"`
	WorkOrder   *ticket.SummaryItem `json:"workOrder,omitempty"`
}

func (e cachedWorkOrderEnvelope) response() *toolv1.WorkOrderToolResponse {
	return &toolv1.WorkOrderToolResponse{
		Ok:          e.OK,
		Status:      e.Status,
		ErrorCode:   e.ErrorCode,
		Observation: e.Observation,
		WorkOrder:   toProtoSummary(e.WorkOrder),
	}
}

func (s *ToolServer) finishWorkOrder(ctx context.Context, id string, result any, env cachedWorkOrderEnvelope) (*toolv1.WorkOrderToolResponse, error) {
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("encode work order result: %w", err)
	}
	env.Observation = string(raw)
	s.persist(ctx, id, func(ctx context.Context) error {
		cache, err := json.Marshal(env)
		if err != nil {
			return err
		}
		if !env.OK {
			return s.agentGov.MarkOperationFailed(ctx, id, env.ErrorCode, string(cache))
		}
		ref := ""
		if env.WorkOrder != nil && env.WorkOrder.WorkOrderID > 0 {
			ref = strconv.FormatInt(env.WorkOrder.WorkOrderID, 10)
		}
		return s.agentGov.MarkOperationSuccess(ctx, id, string(cache), env.Status, ref)
	})
	return env.response(), nil
}

func replayWorkOrderResponse(existing *model.AgentOperation) *toolv1.WorkOrderToolResponse {
	var env cachedWorkOrderEnvelope
	if json.Unmarshal([]byte(existing.ResultObservation), &env) != nil || env.Observation == "" {
		env = cachedWorkOrderEnvelope{
			OK:          existing.Status == agentgov.OpSuccess,
			Status:      existing.ResultStatus,
			ErrorCode:   existing.ErrorCode,
			Observation: existing.ResultObservation,
		}
	}
	return env.response()
}

func (s *ToolServer) QueryWorkOrders(ctx context.Context, req *toolv1.QueryWorkOrdersToolRequest) (*toolv1.QueryWorkOrdersToolResponse, error) {
	if s.ticketSvc == nil {
		return &toolv1.QueryWorkOrdersToolResponse{Observation: ticketUnavailable}, nil
	}
	items, err := s.ticketSvc.QueryCustomerOrders(ctx, req.GetCustomerId(), req.GetDomain(), req.GetSceneCode(),
		req.GetStatus(), req.GetWorkOrderId(), req.GetTicketNo(), int(req.GetLimit()))
	if err != nil {
		return &toolv1.QueryWorkOrdersToolResponse{Observation: failureObservation(err)}, nil
	}
	raw, err := json.Marshal(map[string]any{"ok": true, "items": items, "total": len(items)})
	if err != nil {
		return nil, fmt.Errorf("encode work order list: %w", err)
	}
	resp := &toolv1.QueryWorkOrdersToolResponse{Ok: true, Observation: string(raw), Items: make([]*toolv1.WorkOrderSummaryItem, len(items))}
	for i := range items {
		resp.Items[i] = toProtoSummary(&items[i])
	}
	return resp, nil
}

func toProtoSummary(item *ticket.SummaryItem) *toolv1.WorkOrderSummaryItem {
	if item == nil {
		return nil
	}
	return &toolv1.WorkOrderSummaryItem{
		WorkOrderId:  item.WorkOrderID,
		TicketNo:     item.TicketNo,
		Domain:       item.Domain,
		SceneCode:    item.SceneCode,
		SceneName:    item.SceneName,
		TitleSummary: item.TitleSummary,
		Status:       item.Status,
		Progress:     item.Progress,
		Result:       item.Result,
		CreatedAt:    item.CreatedAt,
		UpdatedAt:    item.UpdatedAt,
	}
}

func failureObservation(err error) string {
	raw, _ := json.Marshal(map[string]any{"ok": false, "message": err.Error()})
	return string(raw)
}

type cachedHandoffEnvelope struct {
	OK          bool   `json:"ok"`
	Mode        string `json:"mode"`
	Observation string `json:"observation"`
}

func (e cachedHandoffEnvelope) response() *toolv1.HumanHandoffToolResponse {
	return &toolv1.HumanHandoffToolResponse{Ok: e.OK, Mode: e.Mode, Observation: e.Observation}
}

func (s *ToolServer) RequestHumanHandoff(ctx context.Context, req *toolv1.HumanHandoffToolRequest) (*toolv1.HumanHandoffToolResponse, error) {
	if s.handoffPort == nil {
		return &toolv1.HumanHandoffToolResponse{Observation: `{"ok":false,"error":"handoff service unavailable"}`}, nil
	}
	op := req.GetCtx()
	conv := op.GetConversationId()
	adm, err := s.begin(ctx, op, agentgov.BeginOperationInput{
		ToolName:         agentgov.ToolHumanHandoff,
		OperationKind:    agentgov.KindHumanHandoff,
		SideEffectLevel:  agentgov.SideEffectIrreversible,
		ArgumentsDigest:  agentgov.DigestHex(conv + "|" + req.GetReason()),
		ArgumentsSummary: "handoff conversation=" + conv,
		BusinessKey:      "handoff:" + conv,
	})
	if err != nil {
		return nil, err
	}
	if adm.Decision == agentgov.DecisionReplay {
		return replayHandoffResponse(adm.Existing), nil
	}
	if adm.Decision != agentgov.DecisionExecute {
		return &toolv1.HumanHandoffToolResponse{Observation: `{"ok":false,"status":"PENDING_RECONCILE","message":"转人工请求正在处理中"}`}, nil
	}

	mode, err := s.handoffPort.TransferToHuman(ctx, conv, op.GetCustomerId(), req.GetReason())
	// 取消发生在执行期间时，交给对账任务确认是否已转人工。
	interrupted := err != nil && ctx.Err() != nil
	var env cachedHandoffEnvelope
	if err != nil {
		env.Observation = failureObservation(err)
	} else {
		raw, _ := json.Marshal(map[string]any{"ok": true, "mode": mode, "message": "已为客户发起转人工服务"})
		env = cachedHandoffEnvelope{OK: true, Mode: mode, Observation: string(raw)}
	}
	id := adm.OperationID
	s.persist(ctx, id, func(ctx context.Context) error {
		cache, err := json.Marshal(env)
		if err != nil {
			return err
		}
		if interrupted {
			return s.agentGov.MarkOperationUnknown(ctx, id, "HANDOFF_FAILED", env.Observation)
		}
		if !env.OK {
			return s.agentGov.MarkOperationFailed(ctx, id, "HANDOFF_FAILED", string(cache))
		}
		return s.agentGov.MarkOperationSuccess(ctx, id, string(cache), mode, conv)
	})
	return env.response(), nil
}

func replayHandoffResponse(existing *model.AgentOperation) *toolv1.HumanHandoffToolResponse {
	var env cachedHandoffEnvelope
	if json.Unmarshal([]byte(existing.ResultObservation), &env) != nil || env.Observation == "" {
		env = cachedHandoffEnvelope{OK: existing.Status == agentgov.OpSuccess, Mode: existing.ResultStatus, Observation: existing.ResultObservation}
	}
	return env.response()
}
