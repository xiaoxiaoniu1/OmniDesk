package pygrpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

var _ port.AiEnginePort = (*Client)(nil)

var errNoClient = status.Error(codes.Unavailable, "ai engine client is not initialized")

// Client 复用到 Python AI 引擎的连接，调用方通过上下文控制每次 RPC 的期限。
type Client struct {
	cli   aiv1.AiEngineServiceClient
	close func() error
}

func NewClient(cfg config.AIEngineConfig, dialOpts ...grpc.DialOption) (*Client, error) {
	addr := strings.TrimSpace(cfg.GRPCAddr)
	switch {
	case addr == "":
		addr = "127.0.0.1:50051"
	case strings.HasPrefix(addr, ":"):
		addr = "127.0.0.1" + addr
	}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	conn, err := grpc.NewClient(addr, append(opts, dialOpts...)...)
	if err != nil {
		return nil, fmt.Errorf("create ai engine grpc client: %w", err)
	}
	return &Client{cli: aiv1.NewAiEngineServiceClient(conn), close: sync.OnceValue(conn.Close)}, nil
}

// NewClientFromConn 借用连接，关闭连接的责任仍归调用方。
func NewClientFromConn(cc grpc.ClientConnInterface) *Client {
	if conn, ok := cc.(*grpc.ClientConn); cc == nil || (ok && conn == nil) {
		return &Client{}
	}
	return &Client{cli: aiv1.NewAiEngineServiceClient(cc)}
}

func (c *Client) Close() error {
	if c == nil || c.close == nil {
		return nil
	}
	return c.close()
}

// StreamAgentReply 串行转发事件，回调退出时一并取消服务端推理。
func (c *Client) StreamAgentReply(ctx context.Context, req *aiv1.AgentReplyRequest, onEvent func(*aiv1.AgentReplyEvent) error) error {
	if req == nil {
		return errors.New("agent reply request is nil")
	}
	if c == nil || c.cli == nil {
		return errNoClient
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := c.cli.StreamAgentReply(streamCtx, req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	for ctx.Err() == nil {
		ev, err := stream.Recv()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if onEvent != nil {
			if err := onEvent(ev); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

// 一元调用保留服务端状态码和消息，供业务层映射错误。
func unary[Req, Resp any](ctx context.Context, c *Client, req *Req,
	call func(aiv1.AiEngineServiceClient, context.Context, *Req, ...grpc.CallOption) (*Resp, error),
) (*Resp, error) {
	if c == nil || c.cli == nil {
		return nil, errNoClient
	}
	return call(c.cli, ctx, req)
}

func (c *Client) Health(ctx context.Context) (*aiv1.HealthResponse, error) {
	return unary(ctx, c, &aiv1.HealthRequest{}, aiv1.AiEngineServiceClient.Health)
}

func (c *Client) ListKnowledgeDocuments(ctx context.Context, req *aiv1.ListKnowledgeDocumentsRequest) (*aiv1.ListKnowledgeDocumentsResponse, error) {
	if req == nil {
		req = &aiv1.ListKnowledgeDocumentsRequest{}
	}
	return unary(ctx, c, req, aiv1.AiEngineServiceClient.ListKnowledgeDocuments)
}

func (c *Client) GetKnowledgeDocument(ctx context.Context, key string) (*aiv1.KnowledgeDocumentDetail, error) {
	return unary(ctx, c, &aiv1.GetKnowledgeDocumentRequest{Key: key}, aiv1.AiEngineServiceClient.GetKnowledgeDocument)
}

func (c *Client) SaveKnowledgeDocument(ctx context.Context, req *aiv1.SaveKnowledgeDocumentRequest) (*aiv1.KnowledgeDocumentDetail, error) {
	if req == nil {
		return nil, errors.New("save knowledge document request is nil")
	}
	return unary(ctx, c, req, aiv1.AiEngineServiceClient.SaveKnowledgeDocument)
}

func (c *Client) TriggerKnowledgeRefresh(ctx context.Context, key string, forceFull bool) (*aiv1.KnowledgeRefreshStatus, error) {
	req := &aiv1.TriggerKnowledgeRefreshRequest{Key: key, ForceFull: forceFull}
	return unary(ctx, c, req, aiv1.AiEngineServiceClient.TriggerKnowledgeRefresh)
}

func (c *Client) GetKnowledgeRefreshStatus(ctx context.Context) (*aiv1.KnowledgeRefreshStatus, error) {
	return unary(ctx, c, &aiv1.GetKnowledgeRefreshStatusRequest{}, aiv1.AiEngineServiceClient.GetKnowledgeRefreshStatus)
}

func (c *Client) SearchKnowledge(ctx context.Context, req *aiv1.SearchKnowledgeRequest) (*aiv1.SearchKnowledgeResponse, error) {
	if req == nil {
		req = &aiv1.SearchKnowledgeRequest{}
	}
	return unary(ctx, c, req, aiv1.AiEngineServiceClient.SearchKnowledge)
}

func (c *Client) ScoreRagBatch(ctx context.Context, req *aiv1.ScoreRagBatchRequest) (*aiv1.ScoreRagBatchResponse, error) {
	if req == nil {
		return nil, errors.New("score rag batch request is nil")
	}
	return unary(ctx, c, req, aiv1.AiEngineServiceClient.ScoreRagBatch)
}
