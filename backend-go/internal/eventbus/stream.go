package eventbus

import (
	"context"
	"errors"
	"strings"
	"time"

	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/redislock"
	imservice "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/im"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
)

// AiEnginePort 按接收顺序同步回调。分片计数器和累计文本只归当前流所有。
type replyStream struct {
	chunk    int32
	lastText string
	final    *aiv1.FinalReplyResult
	fallback *aiv1.FallbackHandoff
}

func (s *replyStream) delta(req *aiv1.AgentReplyRequest, d *aiv1.StreamDelta) []byte {
	if seq := d.GetChunkSeq(); seq > 0 {
		s.chunk = seq
	} else {
		s.chunk++
	}
	text := imservice.WithoutCitations(d.GetCumulativeText(), true)
	reasoning := strings.TrimSpace(d.GetCumulativeReasoning())
	if text != "" {
		s.lastText = text
	}
	if text == "" && reasoning == "" {
		return nil
	}
	return ws.BuildAIMessageDelta(req.ConversationId, req.GenerationId, s.chunk, reasoning, text).Marshal()
}

func (b *Bus) generateReply(ctx context.Context, lease *redislock.Lease, deps dependencies, req *aiv1.AgentReplyRequest, started time.Time) error {
	if deps.promptReader != nil {
		if prompts, revisions, err := deps.promptReader.ActivePrompts(ctx); err == nil {
			req.SystemPrompts, req.PromptRevisions = prompts, revisions
		}
	}
	stream, err := b.receiveStream(ctx, lease, deps, req)
	if err != nil {
		return err
	}
	if err := held(ctx, lease); err != nil {
		return err
	}
	sess, err := b.activeSession(ctx, req.ConversationId, req.GenerationId)
	if err != nil {
		return err
	}
	if sess == nil {
		// 抢占和转人工均不下发旧草稿，外层立即检查是否需要接力。
		return abandonTask(b.db.WithContext(ctx), req.AgentTaskId, time.Now())
	}
	reply := stream.reply(time.Since(started).Milliseconds())
	return b.persistReply(ctx, lease, req, reply, deps.evalRecorder)
}

func (b *Bus) receiveStream(ctx context.Context, lease *redislock.Lease, deps dependencies, req *aiv1.AgentReplyRequest) (replyStream, error) {
	var stream replyStream
	if deps.aiEngine == nil {
		stream.final = &aiv1.FinalReplyResult{
			Content:       "已收到。我可以继续记录您的问题；需要专人处理时请转人工，这段对话会一起交给坐席。",
			AiReplyStatus: "GENERATED",
		}
		return stream, nil
	}
	replyCtx, cancel := context.WithTimeout(ctx, b.replyTimeoutDuration())
	defer cancel()

	var checkErr error
	streamErr := deps.aiEngine.StreamAgentReply(replyCtx, req, func(ev *aiv1.AgentReplyEvent) error {
		if err := replyCtx.Err(); err != nil {
			return err
		}
		if ev == nil {
			return nil
		}
		if err := held(replyCtx, lease); err != nil {
			checkErr = err
			return err
		}
		switch {
		case ev.GetDelta() != nil:
			sess, err := b.activeSession(replyCtx, req.ConversationId, req.GenerationId)
			if err != nil {
				checkErr = err
				return err
			}
			if sess == nil {
				return context.Canceled
			}
			frame := stream.delta(req, ev.GetDelta())
			if len(frame) > 0 && deps.realtimePort != nil {
				_ = deps.realtimePort.PushToCustomer(replyCtx, req.CustomerId, frame)
			}
		case ev.GetFinal() != nil:
			stream.final = ev.GetFinal()
		case ev.GetFallback() != nil:
			stream.fallback = ev.GetFallback()
		}
		return nil
	})
	if checkErr != nil && !errors.Is(checkErr, context.DeadlineExceeded) {
		return stream, checkErr
	}
	stream.finish(streamErr, replyCtx.Err())
	return stream, nil
}

func (s *replyStream) finish(streamErr, ctxErr error) {
	if s.final != nil || s.fallback != nil {
		return
	}
	code := "MODEL_ERROR"
	message := "系统暂时繁忙，请稍后重试，或点击下方按钮转接人工客服。"
	if errors.Is(streamErr, context.DeadlineExceeded) || errors.Is(ctxErr, context.DeadlineExceeded) {
		code = "MODEL_TIMEOUT"
		message = "回复超时，请稍后重试，或点击下方按钮转接人工客服。"
	} else if s.lastText != "" && streamErr == nil {
		s.final = &aiv1.FinalReplyResult{Content: s.lastText, AiReplyStatus: "GENERATED"}
		return
	}
	s.fallback = &aiv1.FallbackHandoff{
		Message:   message,
		ErrorCode: code,
		Card: &aiv1.CardPayload{
			Type:        "human_handoff",
			Title:       "转接人工客服",
			Description: "您可以点击下方按钮转接人工客服，由人工坐席为您继续处理。",
			ActionText:  "转接人工客服",
		},
	}
}
