package faq_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/faqengine"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/faq"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

// parseSQLTuple 解析单行 INSERT INTO ... VALUES (...) 中的单引号字符串与数值字段。
func parseSQLValuesTuple(line string) []string {
	idx := strings.Index(line, "VALUES (")
	if idx < 0 {
		return nil
	}
	s := line[idx+len("VALUES ("):]
	var fields []string
	var cur strings.Builder
	inQuote := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inQuote {
			if ch == '\\' && i+1 < len(s) {
				i++
				switch s[i] {
				case 'n':
					cur.WriteByte('\n')
				case 'r':
					cur.WriteByte('\r')
				case 't':
					cur.WriteByte('\t')
				default:
					cur.WriteByte(s[i])
				}
				continue
			}
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					cur.WriteByte('\'')
					i++
					continue
				}
				inQuote = false
				continue
			}
			cur.WriteByte(ch)
		} else {
			if ch == '\'' {
				inQuote = true
			} else if ch == ',' {
				fields = append(fields, strings.TrimSpace(cur.String()))
				cur.Reset()
			} else if ch == ')' {
				// 闭合括号：若后面紧跟 " ON DUPLICATE" 或 ";" 则结束
				rest := strings.TrimSpace(s[i+1:])
				if strings.HasPrefix(rest, "ON DUPLICATE") || strings.HasPrefix(rest, ";") {
					fields = append(fields, strings.TrimSpace(cur.String()))
					break
				}
				cur.WriteByte(ch)
			} else {
				cur.WriteByte(ch)
			}
		}
	}
	return fields
}

func loadRealFAQImportSQL(t *testing.T) ([]model.FAQItem, []model.FAQVariant) {
	t.Helper()
	sqlPath := filepath.Join("..", "..", "..", "..", "devops", "mysql", "sql", "faq_import.sql")
	rawBytes, err := os.ReadFile(sqlPath)
	if err != nil {
		t.Fatalf("read faq_import.sql: %v", err)
	}
	content := string(rawBytes)

	// 按 INSERT INTO 语句切分（支持多行答案文本）
	reStmt := regexp.MustCompile(`(?s)INSERT INTO ` + "`" + `(faq_item|faq_variant)` + "`" + `.*?ON DUPLICATE KEY UPDATE.*?;`)
	matches := reStmt.FindAllString(content, -1)

	now := time.Now()
	var items []model.FAQItem
	var variants []model.FAQVariant

	for _, stmt := range matches {
		if strings.HasPrefix(stmt, "INSERT INTO `faq_item`") {
			f := parseSQLValuesTuple(stmt)
			if len(f) < 19 {
				continue
			}
			prio, _ := strconv.Atoi(f[16])
			needRev := f[18] == "1"
			ansDetail := f[8]
			if ansDetail == "NULL" {
				ansDetail = ""
			}
			srcID := f[2]
			var srcPtr *string
			if srcID != "" && srcID != "NULL" {
				srcPtr = &srcID
			}
			items = append(items, model.FAQItem{
				FAQID:         f[0],
				Source:        f[1],
				SourceFAQID:   srcPtr,
				Product:       f[3],
				Module:        f[4],
				Question:      f[5],
				QuestionNorm:  f[6],
				AnswerShort:   f[7],
				AnswerDetail:  ansDetail,
				Keywords:      f[9],
				SourceURL:     f[10],
				SourceArticle: f[11],
				Priority:      prio,
				Status:        f[17],
				NeedReview:    needRev,
				CreatedAt:     now,
				UpdatedAt:     now,
			})
		} else if strings.HasPrefix(stmt, "INSERT INTO `faq_variant`") {
			f := parseSQLValuesTuple(stmt)
			if len(f) < 8 {
				continue
			}
			w, _ := strconv.Atoi(f[5])
			variants = append(variants, model.FAQVariant{
				VariantID:    f[0],
				FAQID:        f[1],
				Question:     f[2],
				QuestionNorm: f[3],
				VariantType:  f[4],
				Weight:       w,
				Source:       f[6],
				Status:       f[7],
				CreatedAt:    now,
				UpdatedAt:    now,
			})
		}
	}
	return items, variants
}

func percentileDur(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}

func TestRealFeishuCorpusEvalAndBench(t *testing.T) {
	items, allVariants := loadRealFAQImportSQL(t)
	enabledSet := make(map[string]model.FAQItem)
	for _, it := range items {
		if it.Status == "ENABLED" {
			enabledSet[it.FAQID] = it
		}
	}

	// 将已启用词条下的 COLLOQUIAL / TYPO 同义问按全局 75% 建索引、25% 留出做“未见过问法”盲测（严禁进 exactMap 或 variants）
	var indexedVariants []model.FAQVariant
	var heldOutQueries []model.FAQVariant
	eligibleIdx := 0
	for _, v := range allVariants {
		if v.Status != "ENABLED" {
			continue
		}
		parent, ok := enabledSet[v.FAQID]
		if !ok {
			continue
		}
		if (v.VariantType == "COLLOQUIAL" || v.VariantType == "TYPO") &&
			faqengine.Normalize(v.Question) != faqengine.Normalize(parent.Question) &&
			len([]rune(faqengine.Normalize(v.Question))) >= 6 {
			eligibleIdx++
			if eligibleIdx%4 == 0 {
				heldOutQueries = append(heldOutQueries, v)
				continue
			}
		}
		indexedVariants = append(indexedVariants, v)
	}

	t.Logf("Loaded real Feishu FAQ corpus: total_items=%d enabled_items=%d indexed_variants=%d held_out_blind_queries=%d",
		len(items), len(enabledSet), len(indexedVariants), len(heldOutQueries))

	env := testutil.NewEnv(t)
	if err := env.DB.CreateInBatches(items, 100).Error; err != nil {
		t.Fatalf("insert faq items: %v", err)
	}
	if err := env.DB.CreateInBatches(indexedVariants, 200).Error; err != nil {
		t.Fatalf("insert indexed variants: %v", err)
	}

	// 读取 30 道复杂 RAG 基准题检验“误直答拦截率”
	casesPath := filepath.Join("..", "..", "..", "..", "docs", "rag-retrieval-cases.jsonl")
	rawCases, err := os.ReadFile(casesPath)
	if err != nil {
		t.Fatalf("read rag-retrieval-cases.jsonl: %v", err)
	}
	var ragQuestions []string
	for _, line := range strings.Split(string(rawCases), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var row struct {
			Question string `json:"question"`
		}
		if json.Unmarshal([]byte(line), &row) == nil && row.Question != "" {
			ragQuestions = append(ragQuestions, row.Question)
		}
	}

	// 先观察 Go Bleve CJK 在留出盲测集上的真实 Top1 BM25 得分分布并扫描阈值
	tmpEng := faqengine.NewEngine("", 5*time.Second)
	defer tmpEng.Close()

	var docItems []faqengine.DocItem
	varMap := make(map[string][]faqengine.VariantDoc)
	for _, v := range indexedVariants {
		varMap[v.FAQID] = append(varMap[v.FAQID], faqengine.VariantDoc{
			VariantID:    v.VariantID,
			Question:     v.Question,
			QuestionNorm: v.QuestionNorm,
			VariantType:  v.VariantType,
			Weight:       v.Weight,
		})
	}
	for _, it := range items {
		if it.Status != "ENABLED" {
			continue
		}
		docItems = append(docItems, faqengine.DocItem{
			FAQID:        it.FAQID,
			Product:      it.Product,
			Module:       it.Module,
			Question:     it.Question,
			QuestionNorm: it.QuestionNorm,
			AnswerShort:  it.AnswerShort,
			AnswerDetail: it.AnswerDetail,
			Keywords:     it.Keywords,
			Priority:     it.Priority,
			Variants:     varMap[it.FAQID],
		})
	}

	buildStart := time.Now()
	snap, err := tmpEng.BuildAndSwap(context.Background(), 1, docItems, false)
	if err != nil {
		t.Fatalf("build snapshot: %v", err)
	}
	buildDur := time.Since(buildStart)
	t.Logf("Bleve CJK in-memory snapshot build time (496 docs + %d variants): %v", len(indexedVariants), buildDur)

	// 评估不同 HighScore 阈值下：盲测集命中率、已答 Top1 准确率、全局错答率、Top3 召回率
	for _, hs := range []float64{3.5, 6.0, 9.0, 12.0, 15.0} {
		answered, correct, wrong, top3Hit := 0, 0, 0, 0
		for _, q := range heldOutQueries {
			hits := snap.Search(faqengine.Normalize(q.Question), "", 10)
			for i := 0; i < len(hits) && i < 3; i++ {
				if hits[i].Item.FAQID == q.FAQID {
					top3Hit++
					break
				}
			}
			if len(hits) > 0 {
				top1 := hits[0]
				marginOK := top1.Top2Score <= 0 || (top1.Score/top1.Top2Score >= 1.10)
				if top1.Score >= hs && marginOK && top1.Coverage >= 0.45 && top1.CharSim >= 0.30 {
					answered++
					if top1.Item.FAQID == q.FAQID {
						correct++
					} else {
						wrong++
					}
				}
			}
		}
		ragIntercepted := 0
		for _, rq := range ragQuestions {
			hits := snap.Search(faqengine.Normalize(rq), "", 10)
			if len(hits) > 0 {
				top1 := hits[0]
				marginOK := top1.Top2Score <= 0 || (top1.Score/top1.Top2Score >= 1.10)
				if top1.Score >= hs && marginOK && top1.Coverage >= 0.45 && top1.CharSim >= 0.30 {
					ragIntercepted++
				}
			}
		}
		if answered < 80 || correct < 79 || top3Hit != len(heldOutQueries) || ragIntercepted != 0 {
			t.Errorf("regression at %.1f: answered=%d correct=%d top3=%d intercepted=%d", hs, answered, correct, top3Hit, ragIntercepted)
		}
		prec := 0.0
		if answered > 0 {
			prec = float64(correct) * 100 / float64(answered)
		}
		t.Logf("[Threshold Scan high_score=%.1f] HeldOut=%d | HitRate=%.1f%% (%d/%d) | AnsweredTop1Acc=%.2f%% | GlobalWrongRate=%.2f%% (%d/%d) | Top3BridgeRecall=%.1f%% | RAG30DirectIntercept=%d/30",
			hs, len(heldOutQueries),
			float64(answered)*100/float64(len(heldOutQueries)), answered, len(heldOutQueries),
			prec,
			float64(wrong)*100/float64(len(heldOutQueries)), wrong, len(heldOutQueries),
			float64(top3Hit)*100/float64(len(heldOutQueries)),
			ragIntercepted,
		)
	}

	// 压测 1：纯 Bleve CJK 内存检索延迟与并发 QPS（不走缓存）
	var rawLatencies []time.Duration
	for _, q := range heldOutQueries {
		norm := faqengine.Normalize(q.Question)
		t0 := time.Now()
		_ = snap.Search(norm, "", 10)
		rawLatencies = append(rawLatencies, time.Since(t0))
	}
	sort.Slice(rawLatencies, func(i, j int) bool { return rawLatencies[i] < rawLatencies[j] })
	t.Logf("[Bleve Uncached BM25 Latency] samples=%d P50=%v P95=%v P99=%v",
		len(rawLatencies),
		percentileDur(rawLatencies, 0.50),
		percentileDur(rawLatencies, 0.95),
		percentileDur(rawLatencies, 0.99),
	)

	// 16 协程并发纯 Bleve BM25 QPS 压测
	const workers = 16
	const perWorker = 500
	var ops atomic.Int64
	concStart := time.Now()
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(offset int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				q := heldOutQueries[(offset+i)%len(heldOutQueries)]
				_ = snap.Search(faqengine.Normalize(q.Question), "", 10)
				ops.Add(1)
			}
		}(w * 17)
	}
	wg.Wait()
	concElapsed := time.Since(concStart)
	uncachedQPS := float64(ops.Load()) / concElapsed.Seconds()
	t.Logf("[Bleve 16-Goroutine Concurrent Uncached Throughput] total_queries=%d elapsed=%v QPS=%.0f req/s",
		ops.Load(), concElapsed, uncachedQPS)

	// 压测 2：通过完整 faq.Service（含 L1 LRU + Singleflight + atomic.Pointer 快照）端到端检索延迟与并发 QPS
	// go test 的工作目录在当前包，显式固定与上面 3.5 档相同的门控，避免未加载 YAML 时 FAQ 被关闭。
	cfg := config.FAQConfig{
		Enabled: true, TopK: 10, MinExactLength: 6, HighScore: 3.5, LowScore: 2.5,
		HighMargin: 1.10, MinCoverage: 0.45, MinCharSim: 0.30, RagBridgeLimit: 3,
		HitCacheEnabled: true, NegativeCacheEnabled: true,
	}
	svc := faq.NewService(env.DB, env.RDB, cfg, "")
	defer svc.Close()
	if err := svc.RefreshIndexIfChanged(context.Background(), true); err != nil {
		t.Fatalf("service refresh index: %v", err)
	}

	// 走完整服务，单独校验直答、实际交给 RAG 的候选以及热缓存命中。
	ctx := context.Background()
	match := func(question string) *port.FAQMatchDecision {
		t.Helper()
		d, err := svc.MatchQuestion(ctx, "conv_bench", "cust_bench", question, "")
		if err != nil || d == nil {
			t.Fatalf("MatchQuestion: decision=%v err=%v", d, err)
		}
		return d
	}
	answered, correct, bridged, intercepted := 0, 0, 0, 0
	for _, q := range heldOutQueries {
		d := match(q.Question)
		if d.DirectHit {
			answered++
			if d.MatchedFAQ.FAQID == q.FAQID {
				correct++
			}
			if cached := match(q.Question); cached.MatchType != "CACHE" || cached.MatchedFAQ == nil || cached.MatchedFAQ.FAQID != d.MatchedFAQ.FAQID {
				t.Fatal("inconsistent L1 result")
			}
			continue
		}
		if len(d.BridgeCandidates) > 3 {
			t.Fatal("bridge limit exceeded")
		}
		for _, candidate := range d.BridgeCandidates {
			if candidate.GetFaqId() == q.FAQID {
				bridged++
				break
			}
		}
	}
	for _, question := range ragQuestions {
		if match(question).DirectHit {
			intercepted++
		}
	}
	t.Logf("[FAQ Service] answered=%d correct=%d bridged=%d RAG intercept=%d/%d", answered, correct, bridged, intercepted, len(ragQuestions))
	if len(heldOutQueries) != 85 || answered < 80 || correct < 79 || answered+bridged != len(heldOutQueries) || len(ragQuestions) != 30 || intercepted != 0 {
		t.Fatal("Feishu service regression")
	}

	var cachedLatencies []time.Duration
	for i := 0; i < 1000; i++ {
		q := heldOutQueries[i%50]
		t0 := time.Now()
		_, _ = svc.MatchQuestion(ctx, "conv_bench", "cust_bench", q.Question, "")
		cachedLatencies = append(cachedLatencies, time.Since(t0))
	}
	sort.Slice(cachedLatencies, func(i, j int) bool { return cachedLatencies[i] < cachedLatencies[j] })

	ops.Store(0)
	l1Start := time.Now()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(offset int) {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				q := heldOutQueries[(offset+i)%50]
				_, _ = svc.MatchQuestion(ctx, "conv_bench", "cust_bench", q.Question, "")
				ops.Add(1)
			}
		}(w * 7)
	}
	wg.Wait()
	l1Elapsed := time.Since(l1Start)
	cachedQPS := float64(ops.Load()) / l1Elapsed.Seconds()
	t.Logf("[FAQ Service L1 LRU Cached Match] P50=%v P95=%v P99=%v | 16-Goroutine QPS=%.0f req/s",
		percentileDur(cachedLatencies, 0.50),
		percentileDur(cachedLatencies, 0.95),
		percentileDur(cachedLatencies, 0.99),
		cachedQPS,
	)
}
