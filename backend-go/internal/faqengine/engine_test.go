package faqengine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/faqengine"
)

func TestBleveCJKSearchAndSemanticBoost(t *testing.T) {
	// 构造本地 Embedding Mock 服务（:18080/v1/embeddings 兼容格式）
	embServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		type item struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		data := make([]item, len(req.Input))
		for i, txt := range req.Input {
			vec := []float32{0.1, 0.1, 0.8}
			if strings.Contains(txt, "增值税") || strings.Contains(txt, "专票") {
				vec = []float32{0.95, 0.05, 0.05}
			} else if strings.Contains(txt, "管理员") || strings.Contains(txt, "后台密码") {
				vec = []float32{0.05, 0.95, 0.05}
			}
			data[i] = item{Index: i, Embedding: vec}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer embServer.Close()

	eng := faqengine.NewEngine(embServer.URL, 20*time.Millisecond)
	defer eng.Close()

	docs := []faqengine.DocItem{
		{
			FAQID:        "faq_invoice_1",
			Product:      "飞书财务",
			Module:       "开票管理",
			Question:     "如何申请开具增值税专用发票？",
			AnswerShort:  "请在企业管理后台-账单中心提交增值税专用发票抬头与一般纳税人资质。",
			AnswerDetail: "1. 打开管理后台；2. 进入账单中心；3. 点击申请增值税专用发票。",
			Keywords:     "专票 发票 纳税人",
			Variants: []faqengine.VariantDoc{
				{VariantID: "v1", Question: "怎么开专票", Weight: 100},
				{VariantID: "v2", Question: "企业专票在哪里开", Weight: 100},
			},
			Priority: 10,
		},
		{
			FAQID:       "faq_password_2",
			Product:     "飞书账号",
			Module:      "登录安全",
			Question:    "忘记企业管理员后台登录密码怎么办？",
			AnswerShort: "可通过绑定的管理员手机号或邮箱验证码重置密码。",
			Keywords:    "重置密码 找回密码 登录",
			Variants: []faqengine.VariantDoc{
				{VariantID: "v3", Question: "管理员密码忘了怎么找回", Weight: 100},
			},
			Priority: 5,
		},
	}

	ctx := context.Background()
	snap, err := eng.BuildAndSwap(ctx, 1, docs, true)
	if err != nil || snap == nil || !snap.HasVectors() {
		t.Fatalf("BuildAndSwap failed: snap=%v err=%v", snap, err)
	}

	// 1. 全角/标点归一化后的精确命中（Exact）
	norm1 := faqengine.Normalize("怎么开专票？！")
	exactDoc, ok := eng.Current().Exact(norm1, "", 4)
	if !ok || exactDoc.FAQID != "faq_invoice_1" {
		t.Fatalf("expected Exact hit on variant, got ok=%t doc=%+v", ok, exactDoc)
	}

	// 2. Bleve CJK 中文分词模糊检索命中
	norm2 := faqengine.Normalize("请问申请开具增值税专用发票的流程")
	hits := eng.Current().Search(norm2, "", 5)
	if len(hits) == 0 || hits[0].Item.FAQID != "faq_invoice_1" {
		t.Fatalf("expected CJK BM25 hit for invoice query, got: %+v", hits)
	}

	// 3. 语义向量检索命中
	qVec, err := eng.EmbedQuery(ctx, "怎么拿公司的增值税专票")
	if err != nil {
		t.Fatalf("EmbedQuery failed: %v", err)
	}
	semHits := eng.Current().SearchSemantic(qVec, "", 5)
	if len(semHits) == 0 || semHits[0].Item.FAQID != "faq_invoice_1" {
		t.Fatalf("expected semantic hit faq_invoice_1, got: %+v", semHits)
	}

	// 4. 指代型上下文判断与输入联想
	if !faqengine.IsContextDependent("那这个具体怎么操作呢？") {
		t.Fatal("expected IsContextDependent=true for referential follow-up")
	}
	suggs := eng.Current().SearchSuggestions("专票", "", 5)
	if len(suggs) != 1 || suggs[0].FAQID != "faq_invoice_1" {
		t.Fatalf("SearchSuggestions unexpected: %+v", suggs)
	}
}

func TestConcurrentAtomicSnapshotHotSwapRace(t *testing.T) {
	eng := faqengine.NewEngine("", 10*time.Millisecond)
	defer eng.Close()

	ctx := context.Background()
	initialDocs := []faqengine.DocItem{
		{
			FAQID:       "faq_v0",
			Product:     "飞书",
			Question:    "飞书云文档支持多人协同编辑吗",
			AnswerShort: "支持百人实时在线协同编辑。",
			Keywords:    "云文档 协同 编辑",
		},
	}
	if _, err := eng.BuildAndSwap(ctx, 1, initialDocs, false); err != nil {
		t.Fatalf("initial BuildAndSwap: %v", err)
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})

	// 12 个并发读协程无锁高频检索 CJK 索引
	for r := 0; r < 12; r++ {
		wg.Add(1)
		go func(readerID int) {
			defer wg.Done()
			queries := []string{
				"飞书云文档支持多人协同编辑吗",
				"云文档多人协同",
				"热更新测试问题",
			}
			i := 0
			for {
				select {
				case <-stop:
					return
				default:
					qNorm := faqengine.Normalize(queries[(readerID+i)%len(queries)])
					snap := eng.Current()
					if snap != nil {
						_, _ = snap.Exact(qNorm, "", 4)
						_ = snap.Search(qNorm, "", 5)
						_ = snap.Suggestions("", "", 5, 0)
					}
					i++
				}
			}
		}(r)
	}

	// 主写协程连续构建并原子热切换 12 个新版本快照（伴随延迟退休关闭旧 Bleve 内存索引）
	for v := int64(2); v <= 13; v++ {
		docs := []faqengine.DocItem{
			{
				FAQID:       "faq_v0",
				Product:     "飞书",
				Question:    "飞书云文档支持多人协同编辑吗",
				AnswerShort: "支持百人实时在线协同编辑。",
				Keywords:    "云文档 协同 编辑",
			},
			{
				FAQID:       fmt.Sprintf("faq_dyn_%d", v),
				Product:     "飞书会议",
				Question:    fmt.Sprintf("热更新测试问题版本%d如何开启录制", v),
				AnswerShort: "点击会议底部录制按钮即可。",
				Keywords:    "会议 录制 热更新",
			},
		}
		if _, err := eng.BuildAndSwap(ctx, v, docs, false); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("BuildAndSwap v=%d failed: %v", v, err)
		}
	}

	close(stop)
	wg.Wait()

	if eng.Current().Version() != 13 || eng.Current().Size() != 2 {
		t.Fatalf("unexpected final snapshot version=%d docs=%d", eng.Current().Version(), eng.Current().Size())
	}
}

func TestSnapshotOwnsMutableData(t *testing.T) {
	doc := faqengine.DocItem{
		FAQID: "a", Product: "文档", Question: "云文档共享权限",
		Variants: []faqengine.VariantDoc{{Question: "共享文档"}},
	}
	vectors := map[string][]float32{doc.Question: {1, 0}}
	s, err := faqengine.BuildSnapshot(1, []faqengine.DocItem{doc}, vectors)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	doc.Variants[0].Question = "input changed"
	vectors[doc.Question][0] = 0
	hits := s.SearchSemantic([]float32{1, 0}, "", 1)
	if len(hits) != 1 || hits[0].Score != 1 {
		t.Error("snapshot retained caller-owned vector")
	}
	readers := []func() faqengine.DocItem{
		func() faqengine.DocItem { item, _ := s.FindByID("a"); return item },
		func() faqengine.DocItem { item, _ := s.Exact("共享文档", "", 1); return item },
		func() faqengine.DocItem { return s.Search("云文档共享权限", "", 1)[0].Item },
		func() faqengine.DocItem { return s.SearchSemantic([]float32{1, 0}, "", 1)[0].Item },
		func() faqengine.DocItem { return s.Suggestions("", "", 1, 0)[0] },
		func() faqengine.DocItem { return s.SearchSuggestions("云文档", "", 1)[0] },
	}
	for i, read := range readers {
		item := read()
		if len(item.Variants) != 1 || item.Variants[0].Question != "共享文档" {
			t.Fatalf("reader %d returned mutated variants: %+v", i, item.Variants)
		}
		item.Variants[0].Question = "output changed"
	}
	if item, _ := s.FindByID("a"); item.Variants[0].Question != "共享文档" {
		t.Fatal("search suggestions alias the snapshot")
	}
}

func TestCanceledBuildKeepsPublishedVersion(t *testing.T) {
	e := faqengine.NewEngine("", time.Hour)
	defer e.Close()
	first, err := e.BuildAndSwap(context.Background(), 1, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.BuildAndSwap(ctx, 2, nil, false); err == nil || e.Current() != first || e.PendingRetiredCount() != 0 {
		t.Fatalf("canceled build changed active version: err=%v version=%d", err, e.Version())
	}
}

func TestNormalizePreservesCacheKeys(t *testing.T) {
	for raw, want := range map[string]string{
		"  您好，ＡＢＣ　１２３！打卡呢？": "abc123考勤",
		"我想问一下飞书文档，连接在哪里？":  "云文档链接在哪里",
		"请问视频会与视频会议连接":      "视频会议与视频会议链接",
		"审批单怎么连接":           "审批怎么连接",
		"您好请问怎么打卡吗呢":        "请问怎么考勤吗",
		"～！ 📄【、】·—":         "",
	} {
		if got := faqengine.Normalize(raw); got != want {
			t.Errorf("Normalize(%q)=%q want %q", raw, got, want)
		}
	}
}

func TestConcurrentCloseDrainsRetirements(t *testing.T) {
	for _, delay := range []time.Duration{0, time.Microsecond, time.Hour} {
		e := faqengine.NewEngine("", delay)
		var all []*faqengine.Snapshot
		for v := int64(1); v < 5; v++ {
			s, err := e.BuildAndSwap(context.Background(), v, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			all = append(all, s)
		}
		var wg sync.WaitGroup
		for range 10 {
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, _ = e.BuildAndSwap(context.Background(), 5, nil, false)
			}()
			go func() {
				defer wg.Done()
				_ = e.Close()
			}()
		}
		wg.Wait()
		if e.Current() != nil || e.PendingRetiredCount() != 0 {
			t.Fatalf("active or retired snapshot after close, delay=%v", delay)
		}
		for _, s := range all {
			if !s.IsClosed() {
				t.Fatalf("snapshot v%d leaked", s.Version())
			}
		}
		if _, err := e.BuildAndSwap(context.Background(), 6, nil, false); err == nil {
			t.Fatal("closed engine accepted build")
		}
	}
}

func TestBM25FieldWeightsAndExactAmbiguity(t *testing.T) {
	doc := faqengine.DocItem{
		FAQID: "a", Product: "one", Question: "invoice", Keywords: "invoice",
		Variants: []faqengine.VariantDoc{{Question: "invoice"}},
	}
	s, err := faqengine.BuildSnapshot(1, []faqengine.DocItem{doc}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if item, ok := s.Exact("invoice", "", 1); !ok || item.FAQID != doc.FAQID {
		t.Fatal("same FAQ's own variant treated as ambiguous")
	}
	// 各字段 N=df=1，字段长度等于均值，查询同一词两次。
	want := 2 * (3.0 + 2.0 + 1.5) * math.Log(1.0+0.5/1.5) / (1 + 1.2)
	hits := s.Search("invoice invoice", "one", 2)
	if len(hits) != 1 || math.Abs(hits[0].Score-want) > 1e-12 || hits[0].Coverage != 1 || hits[0].Top2Score != 0 {
		t.Fatalf("score want %.15f, hits=%+v", want, hits)
	}
	second := doc
	second.FAQID, second.Product = "b", "two"
	multi, err := faqengine.BuildSnapshot(2, []faqengine.DocItem{doc, second}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer multi.Close()
	if _, ok := multi.Exact("invoice", "", 1); ok {
		t.Fatal("exact match ambiguous across products")
	}
	if item, ok := multi.Exact("invoice", "two", 1); !ok || item.FAQID != "b" {
		t.Fatal("failed to disambiguate by product")
	}
}
