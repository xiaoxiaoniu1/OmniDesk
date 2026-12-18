package faqengine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultEmbedBatchSize = 128
	defaultRetireDelay    = 15 * time.Second
)

// Engine 管理不可变 FAQ 内存快照的无锁原子读写（atomic.Pointer[Snapshot]）、增量向量缓存与旧快照延迟退役回收。
type Engine struct {
	current      atomic.Pointer[Snapshot]
	rebuildMu    sync.Mutex
	retireDelay  time.Duration
	pendingMu    sync.Mutex
	pendingClose map[*Snapshot]struct{}
	embedMu      sync.RWMutex
	embedCache   map[string][]float32
	ragModelsURL string
	embedModel   string
	httpClient   *http.Client
	closed       atomic.Bool
}

// NewEngine 创建纯 Go Bleve FAQ 检索引擎实例。
func NewEngine(ragModelsURL string, retireDelay time.Duration) *Engine {
	if retireDelay < 0 {
		retireDelay = defaultRetireDelay
	}
	return &Engine{
		retireDelay:  retireDelay,
		pendingClose: make(map[*Snapshot]struct{}),
		embedCache:   make(map[string][]float32),
		ragModelsURL: strings.TrimRight(strings.TrimSpace(ragModelsURL), "/"),
		embedModel:   "BAAI/bge-m3",
		httpClient: &http.Client{
			Timeout: 1500 * time.Millisecond,
		},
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
	if e.closed.Load() {
		return nil, errors.New("faq engine already closed")
	}
	e.rebuildMu.Lock()
	defer e.rebuildMu.Unlock()

	if e.closed.Load() {
		return nil, errors.New("faq engine already closed")
	}

	// 1. 冷启动尚无快照且开启语义计算时，先毫秒级发布纯文本快照，防止首次查询等待向量 HTTP
	if e.current.Load() == nil && semanticEnabled && e.ragModelsURL != "" && len(items) > 0 {
		if boot, err := BuildSnapshot(version, items, nil); err == nil {
			if !e.current.CompareAndSwap(nil, boot) {
				_ = boot.Close()
			}
		}
	}

	// 2. 可选批量计算/复用语义向量（推理服务离线时自动优雅降级为纯 BM25）
	var vectors map[string][]float32
	if semanticEnabled && e.ragModelsURL != "" && len(items) > 0 {
		vectors = e.computeVectors(ctx, items)
	}

	// 3. 构建新快照并原子替换，旧快照进入延迟退役队列
	next, err := BuildSnapshot(version, items, vectors)
	if err != nil {
		return nil, err
	}
	prev := e.current.Swap(next)
	e.retireSnapshot(prev)
	return next, nil
}

// EmbedQuery 请求本地 :18080/v1/embeddings 编码单条在线提问向量并做 L2 归一化。
func (e *Engine) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	text = strings.TrimSpace(text)
	if text == "" || e.ragModelsURL == "" {
		return nil, errors.New("embedding disabled or empty query")
	}
	vecs, err := e.requestEmbeddings(ctx, []string{text})
	if err != nil || len(vecs) == 0 {
		if err == nil {
			err = errors.New("empty embedding response")
		}
		return nil, err
	}
	return vecs[0], nil
}

// Close 关闭当前快照与所有待退役旧快照，释放内存资源。
func (e *Engine) Close() error {
	if e == nil || !e.closed.CompareAndSwap(false, true) {
		return nil
	}
	if cur := e.current.Swap(nil); cur != nil {
		_ = cur.Close()
	}
	e.pendingMu.Lock()
	retired := make([]*Snapshot, 0, len(e.pendingClose))
	for snap := range e.pendingClose {
		retired = append(retired, snap)
	}
	e.pendingClose = make(map[*Snapshot]struct{})
	e.pendingMu.Unlock()

	for _, snap := range retired {
		_ = snap.Close()
	}
	return nil
}

func (e *Engine) retireSnapshot(prev *Snapshot) {
	if prev == nil {
		return
	}
	if e.retireDelay <= 0 || e.closed.Load() {
		_ = prev.Close()
		return
	}
	e.pendingMu.Lock()
	e.pendingClose[prev] = struct{}{}
	e.pendingMu.Unlock()

	time.AfterFunc(e.retireDelay, func() {
		e.pendingMu.Lock()
		_, exists := e.pendingClose[prev]
		delete(e.pendingClose, prev)
		e.pendingMu.Unlock()
		if exists {
			_ = prev.Close()
		}
	})
}

func (e *Engine) computeVectors(ctx context.Context, items []DocItem) map[string][]float32 {
	activeSet := make(map[string]struct{}, len(items)*2)
	for _, it := range items {
		if q := strings.TrimSpace(it.Question); q != "" {
			activeSet[q] = struct{}{}
		}
		for _, v := range it.Variants {
			if vq := strings.TrimSpace(v.Question); vq != "" {
				activeSet[vq] = struct{}{}
			}
		}
	}
	if len(activeSet) == 0 {
		return nil
	}

	result := make(map[string][]float32, len(activeSet))
	var uncached []string

	e.embedMu.RLock()
	for text := range activeSet {
		if cached, ok := e.embedCache[text]; ok && len(cached) > 0 {
			result[text] = cached
		} else {
			uncached = append(uncached, text)
		}
	}
	e.embedMu.RUnlock()

	for from := 0; from < len(uncached); from += defaultEmbedBatchSize {
		to := from + defaultEmbedBatchSize
		if to > len(uncached) {
			to = len(uncached)
		}
		batch := uncached[from:to]
		vecs, err := e.requestEmbeddings(ctx, batch)
		if err != nil || len(vecs) != len(batch) {
			// 推理服务未启动或超时时立刻停止本轮后续批次，避免阻塞索引刷新
			break
		}
		e.embedMu.Lock()
		for i, text := range batch {
			if len(vecs[i]) > 0 {
				e.embedCache[text] = vecs[i]
				result[text] = vecs[i]
			}
		}
		e.embedMu.Unlock()
	}

	// 清理已下架词条的旧缓存向量
	e.embedMu.Lock()
	for k := range e.embedCache {
		if _, active := activeSet[k]; !active {
			delete(e.embedCache, k)
		}
	}
	e.embedMu.Unlock()

	return result
}

type embedReqPayload struct {
	Model       string   `json:"model"`
	Input       []string `json:"input"`
	ReturnDense bool     `json:"return_dense"`
}

type embedRespPayload struct {
	Data []struct {
		Index     int       `json:"index"`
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
	reqCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, e.ragModelsURL+"/v1/embeddings", bytes.NewReader(bodyBytes))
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
		idx := item.Index
		if idx < 0 || idx >= len(texts) || out[idx] != nil {
			idx = i
		}
		out[idx] = normalizeL2(item.Embedding)
	}
	return out, nil
}

func normalizeL2(vec []float32) []float32 {
	if len(vec) == 0 {
		return nil
	}
	var normSq float64
	out := make([]float32, len(vec))
	for i, v := range vec {
		val := float64(v)
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return nil
		}
		out[i] = v
		normSq += val * val
	}
	if normSq > 0 {
		inv := float32(1.0 / math.Sqrt(normSq))
		for i := range out {
			out[i] *= inv
		}
	}
	return out
}
