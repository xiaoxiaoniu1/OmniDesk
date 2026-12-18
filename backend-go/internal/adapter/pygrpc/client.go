package pygrpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

var _ port.AiEnginePort = (*Client)(nil)

// Client 实现 port.AiEnginePort，通过 gRPC 调用 Python AI 引擎（LangGraph + PGVector + RAGAS）。
type Client struct {
	conn *grpc.ClientConn
	cli  aiv1.AiEngineServiceClient
}

// NewClient 根据配置建立到 Python AI 引擎的 gRPC 连接（默认地址 127.0.0.1:50051）。
func NewClient(cfg config.AIEngineConfig, dialOpts ...grpc.DialOption) (*Client, error) {
	// 1. 解析目标 gRPC 地址并兜底默认端口
	addr := strings.TrimSpace(cfg.GRPCAddr)
	if addr == "" {
		addr = "127.0.0.1:50051"
	} else if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}

	// 2. 默认使用内网明文传输凭证，支持外部覆盖自定义拨号参数
	opts := make([]grpc.DialOption, 0, len(dialOpts)+1)
	opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	opts = append(opts, dialOpts...)

	conn, err := grpc.NewClient(addr, opts...)
	if err != nil {
		return nil, fmt.Errorf("create ai engine grpc client (%s): %w", addr, err)
	}
	return &Client{
		conn: conn,
		cli:  aiv1.NewAiEngineServiceClient(conn),
	}, nil
}

// NewClientFromConn 基于已有 gRPC 连接构造适配器（便于单元测试使用 bufconn）。
func NewClientFromConn(cc grpc.ClientConnInterface) *Client {
	return &Client{
		cli: aiv1.NewAiEngineServiceClient(cc),
	}
}

// Close 释放底层 gRPC 连接。
func (c *Client) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// Health 探测 AI 引擎模型与向量索引就绪状态。
func (c *Client) Health(ctx context.Context) (*aiv1.HealthResponse, error) {
	return c.cli.Health(ctx, &aiv1.HealthRequest{})
}

// StreamAgentReply 调用流式智能体回复 RPC，并将上游 Context 取消或回调中止即时传导给服务端流。
func (c *Client) StreamAgentReply(ctx context.Context, req *aiv1.AgentReplyRequest, onEvent func(*aiv1.AgentReplyEvent) error) error {
	if req == nil {
		return errors.New("agent reply request is nil")
	}
	// 1. 派生可取消子上下文，保证回调提前返回错误时立即终止 gRPC 流以通知 Python 端停止推理
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	stream, err := c.cli.StreamAgentReply(streamCtx, req)
	if err != nil {
		return err
	}

	// 2. 循环读取服务端推送的思维链/文本增量或终态事件
	for {
		if err := streamCtx.Err(); err != nil {
			return err
		}
		ev, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			return nil
		}
		if recvErr != nil {
			return recvErr
		}
		if onEvent != nil {
			if cbErr := onEvent(ev); cbErr != nil {
				cancel()
				return cbErr
			}
		}
	}
}

// ListKnowledgeDocuments 分页列出知识库文档元数据。
func (c *Client) ListKnowledgeDocuments(ctx context.Context, req *aiv1.ListKnowledgeDocumentsRequest) (*aiv1.ListKnowledgeDocumentsResponse, error) {
	if req == nil {
		req = &aiv1.ListKnowledgeDocumentsRequest{}
	}
	return c.cli.ListKnowledgeDocuments(ctx, req)
}

// GetKnowledgeDocument 获取指定 key 的知识库文档正文与元数据。
func (c *Client) GetKnowledgeDocument(ctx context.Context, key string) (*aiv1.KnowledgeDocumentDetail, error) {
	return c.cli.GetKnowledgeDocument(ctx, &aiv1.GetKnowledgeDocumentRequest{Key: key})
}

// SaveKnowledgeDocument 保存知识库文档修改。
func (c *Client) SaveKnowledgeDocument(ctx context.Context, req *aiv1.SaveKnowledgeDocumentRequest) (*aiv1.KnowledgeDocumentDetail, error) {
	if req == nil {
		return nil, errors.New("save knowledge document request is nil")
	}
	return c.cli.SaveKnowledgeDocument(ctx, req)
}

// TriggerKnowledgeRefresh 触发单文档增量或全量知识库向量重建。
func (c *Client) TriggerKnowledgeRefresh(ctx context.Context, key string, forceFull bool) (*aiv1.KnowledgeRefreshStatus, error) {
	return c.cli.TriggerKnowledgeRefresh(ctx, &aiv1.TriggerKnowledgeRefreshRequest{
		Key:       key,
		ForceFull: forceFull,
	})
}

// GetKnowledgeRefreshStatus 查询最近一次知识库索引同步进度。
func (c *Client) GetKnowledgeRefreshStatus(ctx context.Context) (*aiv1.KnowledgeRefreshStatus, error) {
	return c.cli.GetKnowledgeRefreshStatus(ctx, &aiv1.GetKnowledgeRefreshStatusRequest{})
}

// SearchKnowledge 执行混合检索。
func (c *Client) SearchKnowledge(ctx context.Context, req *aiv1.SearchKnowledgeRequest) (*aiv1.SearchKnowledgeResponse, error) {
	if req == nil {
		req = &aiv1.SearchKnowledgeRequest{}
	}
	return c.cli.SearchKnowledge(ctx, req)
}

// ScoreRagBatch 调用 Python RAGAS 裁判引擎批量算分。
func (c *Client) ScoreRagBatch(ctx context.Context, req *aiv1.ScoreRagBatchRequest) (*aiv1.ScoreRagBatchResponse, error) {
	if req == nil {
		return nil, errors.New("score rag batch request is nil")
	}
	return c.cli.ScoreRagBatch(ctx, req)
}
