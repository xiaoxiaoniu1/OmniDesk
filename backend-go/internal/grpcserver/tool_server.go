package grpcserver

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	toolv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/tool/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/agentgov"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/ticket"
	"google.golang.org/grpc"
)

// ToolServer 实现 toolv1.BusinessToolServiceServer，供 Python Agent 在 ReAct 工具执行阶段幂等回调 Go 状态机。
type ToolServer struct {
	toolv1.UnimplementedBusinessToolServiceServer
	ticketSvc   *ticket.Service
	agentGov    *agentgov.Service
	handoffPort port.IMHandoffPort
}

// NewToolServer 构造 Go 业务工具 gRPC 服务端。
func NewToolServer(ticketSvc *ticket.Service, agentGov *agentgov.Service, handoffPort port.IMHandoffPort) *ToolServer {
	return &ToolServer{
		ticketSvc:   ticketSvc,
		agentGov:    agentGov,
		handoffPort: handoffPort,
	}
}

// Register 将 BusinessToolService 注册至指定的 gRPC Server。
func (s *ToolServer) Register(registrar grpc.ServiceRegistrar) {
	toolv1.RegisterBusinessToolServiceServer(registrar, s)
}

// NewGRPCServer 构造并注册好 BusinessToolService 的 *grpc.Server 实例。
func NewGRPCServer(toolSrv *ToolServer, opts ...grpc.ServerOption) *grpc.Server {
	srv := grpc.NewServer(opts...)
	if toolSrv != nil {
		toolSrv.Register(srv)
	}
	return srv
}

type cachedWorkOrderEnvelope struct {
	OK          bool                      `json:"ok"`
	Status      string                    `json:"status"`
	ErrorCode   string                    `json:"errorCode,omitempty"`
	Observation string                    `json:"observation"`
	WorkOrder   *ticket.SummaryItem       `json:"workOrder,omitempty"`
}

type cachedHandoffEnvelope struct {
	OK          bool   `json:"ok"`
	Mode        string `json:"mode"`
	Observation string `json:"observation"`
}

// CreateWorkOrder 执行 8 场景工单创建或 Bug 工单增量更新，并通过 agentgov WAL 实现跨重试幂等与可逆标记。
func (s *ToolServer) CreateWorkOrder(ctx context.Context, req *toolv1.CreateWorkOrderToolRequest) (*toolv1.WorkOrderToolResponse, error) {
	if s.ticketSvc == nil {
		return &toolv1.WorkOrderToolResponse{
			Ok:          false,
			Status:      "INTERNAL_ERROR",
			ErrorCode:   "TICKET_SERVICE_UNAVAILABLE",
			Observation: `{"ok":false,"error":"ticket service unavailable"}`,
		}, nil
	}

	opCtx := req.GetCtx()
	payload, parseErr := decodePayloadJSON(req.GetPayloadJson())
	if parseErr != nil {
		return &toolv1.WorkOrderToolResponse{
			Ok:          false,
			Status:      "VALIDATION_ERROR",
			ErrorCode:   "INVALID_PAYLOAD_JSON",
			Observation: `{"ok":false,"status":"VALIDATION_ERROR","error_code":"INVALID_PAYLOAD_JSON","message":"payload_json 不是合法的 JSON 对象"}`,
		}, nil
	}

	sceneMeta, sceneOK := ticket.ParseScene(req.GetSceneCode())
	if sceneOK && sceneMeta.Code == ticket.SceneBugGeneral {
		if _, hasTitle := payload["ticket_title"]; !hasTitle && strings.TrimSpace(req.GetTitleSummary()) != "" {
			if _, isUpdate := payload["work_order_id"]; !isUpdate {
				payload["ticket_title"] = strings.TrimSpace(req.GetTitleSummary())
			}
		}
		if _, hasMod := payload["module_name"]; !hasMod && strings.TrimSpace(req.GetModuleName()) != "" {
			payload["module_name"] = strings.TrimSpace(req.GetModuleName())
		}
		if len(req.GetAttachmentIds()) > 0 {
			if _, hasImg := payload["original_image_list"]; !hasImg {
				payload["original_image_list"] = req.GetAttachmentIds()
			}
		}
	}

	_, isUpdate := payload["work_order_id"]
	opKind := agentgov.KindWorkOrderCreate
	sideEffect := agentgov.SideEffectIrreversible
	businessKey := ""
	if isUpdate {
		opKind = agentgov.KindWorkOrderUpdate
		businessKey = fmt.Sprintf("wo:%v", payload["work_order_id"])
	} else if sceneOK {
		if sceneMeta.Code == ticket.SceneBugGeneral {
			sideEffect = agentgov.SideEffectReversible
		}
		gen := strings.TrimSpace(opCtx.GetGenerationId())
		if gen != "" {
			businessKey = gen + ":" + string(sceneMeta.Code)
		} else {
			businessKey = fmt.Sprintf("%s:%s:%s", opCtx.GetCustomerId(), opCtx.GetSourceMessageId(), sceneMeta.Code)
		}
	}

	argSummary := fmt.Sprintf("scene=%s update=%t", strings.TrimSpace(req.GetSceneCode()), isUpdate)
	argDigest := agentgov.DigestHex(req.GetSceneCode() + "|" + req.GetPayloadJson())

	var opID string
	if s.agentGov != nil && opCtx != nil && strings.TrimSpace(opCtx.GetOperationId()) != "" {
		toolName := strings.TrimSpace(opCtx.GetToolName())
		if toolName == "" {
			toolName = agentgov.ToolWorkOrderCreate
		}
		adm, err := s.agentGov.BeginOperation(ctx, agentgov.BeginOperationInput{
			OperationID:      opCtx.GetOperationId(),
			TaskID:           opCtx.GetAgentTaskId(),
			ConversationID:   opCtx.GetConversationId(),
			SessionID:        opCtx.GetSessionId(),
			CustomerID:       opCtx.GetCustomerId(),
			GenerationID:     opCtx.GetGenerationId(),
			SourceMessageID:  opCtx.GetSourceMessageId(),
			StepNo:           int(opCtx.GetStepNo()),
			ToolName:         toolName,
			OperationKind:    opKind,
			SideEffectLevel:  sideEffect,
			ArgumentsDigest:  argDigest,
			ArgumentsSummary: argSummary,
			BusinessKey:      businessKey,
			Retryable:        false,
		})
		if err != nil {
			return nil, err
		}
		if adm.Decision == agentgov.DecisionReplay && adm.Existing != nil {
			return replayWorkOrderResponse(adm.Existing), nil
		}
		if adm.Decision == agentgov.DecisionPendingReconcile {
			return &toolv1.WorkOrderToolResponse{
				Ok:          false,
				Status:      "PENDING_RECONCILE",
				ErrorCode:   "OPERATION_PENDING_RECONCILE",
				Observation: `{"ok":false,"status":"PENDING_RECONCILE","message":"同一操作正在执行或待对账核实，请勿重复提交"}`,
			}, nil
		}
		opID = adm.OperationID
	}

	actor := ticket.ActorContext{
		CustomerID:      opCtx.GetCustomerId(),
		ConversationID:  opCtx.GetConversationId(),
		SessionID:       opCtx.GetSessionId(),
		GenerationID:    opCtx.GetGenerationId(),
		SourceMessageID: opCtx.GetSourceMessageId(),
	}
	res, err := s.ticketSvc.CreateOrUpdate(ctx, actor, req.GetSceneCode(), payload)
	if err != nil {
		if s.agentGov != nil && opID != "" {
			_ = s.agentGov.MarkOperationUnknown(ctx, opID, "DB_EXECUTION_ERROR", err.Error())
		}
		return nil, err
	}

	obsBytes, _ := json.Marshal(res)
	obs := string(obsBytes)
	protoSummary := toProtoSummary(res.WorkOrder)
	resp := &toolv1.WorkOrderToolResponse{
		Ok:          res.OK,
		Status:      res.Status,
		ErrorCode:   res.ErrorCode,
		Observation: obs,
		WorkOrder:   protoSummary,
	}

	if s.agentGov != nil && opID != "" {
		cacheStr := encodeWorkOrderEnvelope(res.OK, res.Status, res.ErrorCode, obs, res.WorkOrder)
		if res.OK {
			extRef := ""
			if res.WorkOrder != nil && res.WorkOrder.WorkOrderID > 0 {
				extRef = strconv.FormatInt(res.WorkOrder.WorkOrderID, 10)
			}
			_ = s.agentGov.MarkOperationSuccess(ctx, opID, cacheStr, res.Status, extRef)
		} else {
			_ = s.agentGov.MarkOperationFailed(ctx, opID, res.ErrorCode, cacheStr)
		}
	}
	return resp, nil
}

// CancelWorkOrder 执行客户取消工单工具回调，并通过 agentgov WAL 保证幂等记账。
func (s *ToolServer) CancelWorkOrder(ctx context.Context, req *toolv1.CancelWorkOrderToolRequest) (*toolv1.WorkOrderToolResponse, error) {
	if s.ticketSvc == nil {
		return &toolv1.WorkOrderToolResponse{
			Ok:          false,
			Status:      "INTERNAL_ERROR",
			ErrorCode:   "TICKET_SERVICE_UNAVAILABLE",
			Observation: `{"ok":false,"error":"ticket service unavailable"}`,
		}, nil
	}

	opCtx := req.GetCtx()
	businessKey := fmt.Sprintf("wo:%d:%s", req.GetWorkOrderId(), strings.TrimSpace(req.GetTicketNo()))
	argSummary := fmt.Sprintf("workOrderId=%d ticketNo=%s", req.GetWorkOrderId(), strings.TrimSpace(req.GetTicketNo()))

	var opID string
	if s.agentGov != nil && opCtx != nil && strings.TrimSpace(opCtx.GetOperationId()) != "" {
		toolName := strings.TrimSpace(opCtx.GetToolName())
		if toolName == "" {
			toolName = agentgov.ToolWorkOrderCancel
		}
		adm, err := s.agentGov.BeginOperation(ctx, agentgov.BeginOperationInput{
			OperationID:      opCtx.GetOperationId(),
			TaskID:           opCtx.GetAgentTaskId(),
			ConversationID:   opCtx.GetConversationId(),
			SessionID:        opCtx.GetSessionId(),
			CustomerID:       opCtx.GetCustomerId(),
			GenerationID:     opCtx.GetGenerationId(),
			SourceMessageID:  opCtx.GetSourceMessageId(),
			StepNo:           int(opCtx.GetStepNo()),
			ToolName:         toolName,
			OperationKind:    agentgov.KindWorkOrderCancel,
			SideEffectLevel:  agentgov.SideEffectIrreversible,
			ArgumentsDigest:  agentgov.DigestHex(businessKey),
			ArgumentsSummary: argSummary,
			BusinessKey:      businessKey,
			Retryable:        false,
		})
		if err != nil {
			return nil, err
		}
		if adm.Decision == agentgov.DecisionReplay && adm.Existing != nil {
			return replayWorkOrderResponse(adm.Existing), nil
		}
		if adm.Decision == agentgov.DecisionPendingReconcile {
			return &toolv1.WorkOrderToolResponse{
				Ok:          false,
				Status:      "PENDING_RECONCILE",
				ErrorCode:   "OPERATION_PENDING_RECONCILE",
				Observation: `{"ok":false,"status":"PENDING_RECONCILE","message":"同一取消操作正在执行或待核实"}`,
			}, nil
		}
		opID = adm.OperationID
	}

	actor := ticket.ActorContext{
		CustomerID:      opCtx.GetCustomerId(),
		ConversationID:  opCtx.GetConversationId(),
		SessionID:       opCtx.GetSessionId(),
		GenerationID:    opCtx.GetGenerationId(),
		SourceMessageID: opCtx.GetSourceMessageId(),
	}
	res, err := s.ticketSvc.Cancel(ctx, actor, "", req.GetWorkOrderId(), req.GetTicketNo(), req.GetReason())
	if err != nil {
		if s.agentGov != nil && opID != "" {
			_ = s.agentGov.MarkOperationUnknown(ctx, opID, "DB_EXECUTION_ERROR", err.Error())
		}
		return nil, err
	}

	obsBytes, _ := json.Marshal(res)
	obs := string(obsBytes)
	resp := &toolv1.WorkOrderToolResponse{
		Ok:          res.OK,
		Status:      res.Status,
		ErrorCode:   res.ErrorCode,
		Observation: obs,
		WorkOrder:   toProtoSummary(res.WorkOrder),
	}

	if s.agentGov != nil && opID != "" {
		cacheStr := encodeWorkOrderEnvelope(res.OK, res.Status, res.ErrorCode, obs, res.WorkOrder)
		if res.OK {
			extRef := ""
			if res.WorkOrder != nil && res.WorkOrder.WorkOrderID > 0 {
				extRef = strconv.FormatInt(res.WorkOrder.WorkOrderID, 10)
			}
			_ = s.agentGov.MarkOperationSuccess(ctx, opID, cacheStr, res.Status, extRef)
		} else {
			_ = s.agentGov.MarkOperationFailed(ctx, opID, res.ErrorCode, cacheStr)
		}
	}
	return resp, nil
}

// QueryWorkOrders 只读查询客户本人近期脱敏工单状态。
func (s *ToolServer) QueryWorkOrders(ctx context.Context, req *toolv1.QueryWorkOrdersToolRequest) (*toolv1.QueryWorkOrdersToolResponse, error) {
	if s.ticketSvc == nil {
		return &toolv1.QueryWorkOrdersToolResponse{
			Ok:          false,
			Observation: `{"ok":false,"error":"ticket service unavailable"}`,
		}, nil
	}
	items, err := s.ticketSvc.QueryCustomerOrders(
		ctx,
		req.GetCustomerId(),
		req.GetDomain(),
		req.GetSceneCode(),
		req.GetStatus(),
		req.GetWorkOrderId(),
		req.GetTicketNo(),
		int(req.GetLimit()),
	)
	if err != nil {
		obsBytes, _ := json.Marshal(map[string]any{
			"ok":      false,
			"message": err.Error(),
		})
		return &toolv1.QueryWorkOrdersToolResponse{
			Ok:          false,
			Observation: string(obsBytes),
		}, nil
	}

	protoItems := make([]*toolv1.WorkOrderSummaryItem, 0, len(items))
	for i := range items {
		protoItems = append(protoItems, toProtoSummary(&items[i]))
	}
	obsBytes, _ := json.Marshal(map[string]any{
		"ok":    true,
		"total": len(items),
		"items": items,
	})
	return &toolv1.QueryWorkOrdersToolResponse{
		Ok:          true,
		Observation: string(obsBytes),
		Items:       protoItems,
	}, nil
}

// RequestHumanHandoff 触发客户会话转人工并写入 agentgov WAL 幂等保护。
func (s *ToolServer) RequestHumanHandoff(ctx context.Context, req *toolv1.HumanHandoffToolRequest) (*toolv1.HumanHandoffToolResponse, error) {
	if s.handoffPort == nil {
		return &toolv1.HumanHandoffToolResponse{
			Ok:          false,
			Observation: `{"ok":false,"error":"handoff service unavailable"}`,
		}, nil
	}

	opCtx := req.GetCtx()
	var opID string
	if s.agentGov != nil && opCtx != nil && strings.TrimSpace(opCtx.GetOperationId()) != "" {
		toolName := strings.TrimSpace(opCtx.GetToolName())
		if toolName == "" {
			toolName = agentgov.ToolHumanHandoff
		}
		adm, err := s.agentGov.BeginOperation(ctx, agentgov.BeginOperationInput{
			OperationID:      opCtx.GetOperationId(),
			TaskID:           opCtx.GetAgentTaskId(),
			ConversationID:   opCtx.GetConversationId(),
			SessionID:        opCtx.GetSessionId(),
			CustomerID:       opCtx.GetCustomerId(),
			GenerationID:     opCtx.GetGenerationId(),
			SourceMessageID:  opCtx.GetSourceMessageId(),
			StepNo:           int(opCtx.GetStepNo()),
			ToolName:         toolName,
			OperationKind:    agentgov.KindHumanHandoff,
			SideEffectLevel:  agentgov.SideEffectIrreversible,
			ArgumentsDigest:  agentgov.DigestHex(opCtx.GetConversationId() + "|" + req.GetReason()),
			ArgumentsSummary: "handoff conversation=" + opCtx.GetConversationId(),
			BusinessKey:      "handoff:" + opCtx.GetConversationId(),
			Retryable:        false,
		})
		if err != nil {
			return nil, err
		}
		if adm.Decision == agentgov.DecisionReplay && adm.Existing != nil {
			return replayHandoffResponse(adm.Existing), nil
		}
		if adm.Decision == agentgov.DecisionPendingReconcile {
			return &toolv1.HumanHandoffToolResponse{
				Ok:          false,
				Observation: `{"ok":false,"status":"PENDING_RECONCILE","message":"转人工请求正在处理中"}`,
			}, nil
		}
		opID = adm.OperationID
	}

	mode, err := s.handoffPort.TransferToHuman(ctx, opCtx.GetConversationId(), opCtx.GetCustomerId(), req.GetReason())
	if err != nil {
		obsBytes, _ := json.Marshal(map[string]any{
			"ok":      false,
			"message": err.Error(),
		})
		obs := string(obsBytes)
		if s.agentGov != nil && opID != "" {
			envBytes, _ := json.Marshal(cachedHandoffEnvelope{OK: false, Mode: "", Observation: obs})
			_ = s.agentGov.MarkOperationFailed(ctx, opID, "HANDOFF_FAILED", string(envBytes))
		}
		return &toolv1.HumanHandoffToolResponse{
			Ok:          false,
			Observation: obs,
		}, nil
	}

	obsBytes, _ := json.Marshal(map[string]any{
		"ok":      true,
		"mode":    mode,
		"message": "已为客户发起转人工服务",
	})
	obs := string(obsBytes)
	if s.agentGov != nil && opID != "" {
		envBytes, _ := json.Marshal(cachedHandoffEnvelope{OK: true, Mode: mode, Observation: obs})
		_ = s.agentGov.MarkOperationSuccess(ctx, opID, string(envBytes), mode, opCtx.GetConversationId())
	}
	return &toolv1.HumanHandoffToolResponse{
		Ok:          true,
		Mode:        mode,
		Observation: obs,
	}, nil
}

func decodePayloadJSON(raw string) (map[string]any, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return make(map[string]any), nil
	}
	var out map[string]any
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil || out == nil {
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("payload must be JSON object")
	}
	return out, nil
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

func encodeWorkOrderEnvelope(ok bool, status, errCode, obs string, wo *ticket.SummaryItem) string {
	b, _ := json.Marshal(cachedWorkOrderEnvelope{
		OK:          ok,
		Status:      status,
		ErrorCode:   errCode,
		Observation: obs,
		WorkOrder:   wo,
	})
	return string(b)
}

func replayWorkOrderResponse(existing *model.AgentOperation) *toolv1.WorkOrderToolResponse {
	var env cachedWorkOrderEnvelope
	if existing.ResultObservation != "" && json.Unmarshal([]byte(existing.ResultObservation), &env) == nil && env.Observation != "" {
		return &toolv1.WorkOrderToolResponse{
			Ok:          env.OK,
			Status:      env.Status,
			ErrorCode:   env.ErrorCode,
			Observation: env.Observation,
			WorkOrder:   toProtoSummary(env.WorkOrder),
		}
	}
	return &toolv1.WorkOrderToolResponse{
		Ok:          existing.Status == agentgov.OpSuccess,
		Status:      existing.ResultStatus,
		ErrorCode:   existing.ErrorCode,
		Observation: existing.ResultObservation,
	}
}

func replayHandoffResponse(existing *model.AgentOperation) *toolv1.HumanHandoffToolResponse {
	var env cachedHandoffEnvelope
	if existing.ResultObservation != "" && json.Unmarshal([]byte(existing.ResultObservation), &env) == nil && env.Observation != "" {
		return &toolv1.HumanHandoffToolResponse{
			Ok:          env.OK,
			Mode:        env.Mode,
			Observation: env.Observation,
		}
	}
	return &toolv1.HumanHandoffToolResponse{
		Ok:          existing.Status == agentgov.OpSuccess,
		Mode:        existing.ResultStatus,
		Observation: existing.ResultObservation,
	}
}
