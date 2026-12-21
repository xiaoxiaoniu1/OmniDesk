package faqengine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultEmbedBatchSize = 128
	defaultRetireDelay    = 15 * time.Second
)

var errEngineClosed = errors.New("faq engine already closed")

// Engine 使用单写者构建不可变快照。读路径只加载 current，不参与构建和退役同步。
type Engine struct {
	current   atomic.Pointer[Snapshot]
	building  chan struct{}
	lifetime  context.Context
	stop      context.CancelFunc
	closeOnce sync.Once

	retireDelay  time.Duration
	pendingMu    sync.Mutex
	pendingClose map[*Snapshot]*time.Timer
	retiring     sync.WaitGroup

	embedCache   map[string][]float32 // 仅构建者读写，向量发布后永不修改
	ragModelsURL string
	embedModel   string
	httpClient   *http.Client
}

func NewEngine(ragModelsURL string, retireDelay time.Duration) *Engine {
	if retireDelay < 0 {
		retireDelay = defaultRetireDelay
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Engine{
		building:     make(chan struct{}, 1),
		lifetime:     ctx,
		stop:         cancel,
		retireDelay:  retireDelay,
		pendingClose: make(map[*Snapshot]*time.Timer),
		ragModelsURL: strings.TrimRight(strings.TrimSpace(ragModelsURL), "/"),
		embedModel:   "BAAI/bge-m3",
		httpClient:   &http.Client{Timeout: 1500 * time.Millisecond},
	}
}

// Current 无锁读取当前生效的不可变索引快照。
func (e *Engine) Current() *Snapshot {
	if e == nil {
		return nil
	}
	return e.current.Load()
}

// Version 返回当前已加载快照版本号；尚未加载时返回 0。
func (e *Engine) Version() int64 {
	if snap := e.Current(); snap != nil {
		return snap.Version()
	}
	return 0
}

// PendingRetiredCount 返回尚处于宽限期等待关闭的旧快照数量（供观测与单测校验）。
func (e *Engine) PendingRetiredCount() int {
	e.pendingMu.Lock()
	defer e.pendingMu.Unlock()
	return len(e.pendingClose)
}

// BuildAndSwap 构建新版本快照并通过 atomic.Pointer 原子热切换，旧快照在宽限期后安全 Close。
func (e *Engine) BuildAndSwap(ctx context.Context, version int64, items []DocItem, semanticEnabled bool) (*Snapshot, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-e.lifetime.Done():
		return nil, errEngineClosed
	case e.building <- struct{}{}:
	}
	defer func() { <-e.building }()
	if e.lifetime.Err() != nil {
		return nil, errEngineClosed
	}
	buildCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(e.lifetime, cancel)
	defer stop()
	defer cancel()

	var vectors map[string][]float32
	if semanticEnabled && e.ragModelsURL != "" && len(items) > 0 {
		// 首次启动先让 BM25 可用，向量端不可达时保留这份快照。
		var boot *Snapshot
		if e.Current() == nil {
			var err error
			boot, err = e.buildAndPublish(buildCtx, version, items, nil)
			if err != nil {
				return nil, err
			}
		}
		vectors = e.computeVectors(buildCtx, items)
		if err := buildCtx.Err(); err != nil {
			return nil, err
		}
		e.embedCache = vectors
		if boot != nil && len(vectors) == 0 {
			return boot, nil
		}
	}
	return e.buildAndPublish(buildCtx, version, items, vectors)
}

func (e *Engine) buildAndPublish(ctx context.Context, version int64, items []DocItem, vectors map[string][]float32) (*Snapshot, error) {
	next, err := buildSnapshot(ctx, version, items, vectors)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = next.Close()
		return nil, err
	}
	e.retireSnapshot(e.current.Swap(next))
	return next, nil
}

// EmbedQuery 请求本地 :18080/v1/embeddings 编码单条在线提问向量并做 L2 归一化。
func (e *Engine) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	text = strings.TrimSpace(text)
	if text == "" || e.ragModelsURL == "" {
		return nil, errors.New("embedding disabled or empty query")
	}
	if e.lifetime.Err() != nil {
		return nil, errEngineClosed
	}
	vecs, err := e.requestEmbeddings(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	return vecs[0], nil
}

// Close 取消在途构建，等待单写者退出后再接管尚未触发的退役定时器。
func (e *Engine) Close() error {
	if e == nil {
		return nil
	}
	e.closeOnce.Do(func() {
		e.stop()
		e.building <- struct{}{}
		defer func() { <-e.building }()
		_ = e.current.Swap(nil).Close()
		e.embedCache = nil
		e.pendingMu.Lock()
		pending := e.pendingClose
		e.pendingClose = nil
		e.pendingMu.Unlock()
		for snap, timer := range pending {
			if timer.Stop() {
				_ = snap.Close()
				e.retiring.Done()
			}
		}
		e.retiring.Wait()
	})
	return nil
}

func (e *Engine) retireSnapshot(prev *Snapshot) {
	if prev == nil {
		return
	}
	if e.retireDelay <= 0 {
		_ = prev.Close()
		return
	}
	e.pendingMu.Lock()
	defer e.pendingMu.Unlock()
	e.retiring.Add(1)
	e.pendingClose[prev] = time.AfterFunc(e.retireDelay, func() {
		defer e.retiring.Done()
		_ = prev.Close()
		e.pendingMu.Lock()
		delete(e.pendingClose, prev)
		e.pendingMu.Unlock()
	})
}

// computeVectors 复用仍在索引内的向量，以新映射一次性淘汰下架问题。
func (e *Engine) computeVectors(ctx context.Context, items []DocItem) map[string][]float32 {
	result := make(map[string][]float32, len(items)*2)
	var missing []string
	collect := func(text string) {
		text = strings.TrimSpace(text)
		if _, seen := result[text]; seen || text == "" {
			return
		}
		result[text] = e.embedCache[text]
		if len(result[text]) == 0 {
			missing = append(missing, text)
		}
	}
	for i := range items {
		collect(items[i].Question)
		for _, v := range items[i].Variants {
			collect(v.Question)
		}
	}
	for batch := range slices.Chunk(missing, defaultEmbedBatchSize) {
		vectors, err := e.requestEmbeddings(ctx, batch)
		if err != nil {
			break
		}
		for i, text := range batch {
			result[text] = vectors[i]
		}
	}
	for _, text := range missing {
		if len(result[text]) == 0 {
			delete(result, text)
		}
	}
	return result
}

type embedReqPayload struct {
	Model       string   `json:"model"`
	Input       []string `json:"input"`
	ReturnDense bool     `json:"return_dense"`
}

type embedRespPayload struct {
	Data []struct {
		Index     *int      `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
}

func (e *Engine) requestEmbeddings(ctx context.Context, texts []string) ([][]float32, error) {
	bodyBytes, err := json.Marshal(embedReqPayload{
		Model:       e.embedModel,
		Input:       texts,
		ReturnDense: true,
	})
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, e.ragModelsURL+"/v1/embeddings", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := e.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("embeddings status %d", resp.StatusCode)
	}

	var parsed embedRespPayload
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, err
	}
	if len(parsed.Data) != len(texts) {
		return nil, fmt.Errorf("embeddings size mismatch: got %d want %d", len(parsed.Data), len(texts))
	}

	out := make([][]float32, len(texts))
	for i, item := range parsed.Data {
		idx := i
		if item.Index != nil {
			idx = *item.Index
		}
		if idx < 0 || idx >= len(texts) || out[idx] != nil {
			return nil, errors.New("invalid embedding index")
		}
		out[idx] = normalizeL2(item.Embedding)
		if len(out[idx]) == 0 {
			return nil, errors.New("empty or invalid embedding")
		}
	}
	return out, nil
}

func normalizeL2(vec []float32) []float32 {
	if len(vec) == 0 {
		return nil
	}
	var normSq float64
	for _, v := range vec {
		val := float64(v)
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return nil
		}
		normSq += val * val
	}
	if normSq > 0 {
		inv := float32(1.0 / math.Sqrt(normSq))
		for i := range vec {
			vec[i] *= inv
		}
	}
	return vec
}
