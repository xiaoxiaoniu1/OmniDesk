package eval_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	evalhandler "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/handler/eval"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/eval"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

func TestBadCaseFilterAndWhiteBoxContract(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := eval.NewService(env.DB, nil, config.EvalConfig{}, nil, nil, nil)
	defer svc.Close()
	if err := env.DB.Create(&model.RagEvalRun{RunID: "run", Status: eval.StatusSucceeded}).Error; err != nil {
		t.Fatal(err)
	}
	low, edge, no := 0.59, 0.6, false
	rows := []model.RagEvalResult{
		{RunID: "run", ResultID: "low", FactualCorrectness: &low, AgentTraceJSON: `[{"tool":"search"}]`, RetrievedContextsJSON: `[{"doc_id":"doc","text":"evidence"}]`, MetricDetailsJSON: `{"judge":"ok"}`},
		{RunID: "run", ResultID: "boundary", Faithfulness: &edge},
		{RunID: "run", ResultID: "unscored"},
		{RunID: "run", ResultID: "routing", RoutingMatched: &no},
		{RunID: "run", ResultID: "evidence", SourceEvidencePassed: &no},
		{RunID: "run", ResultID: "failed", ReviewStatus: "GENERATION_FAILURE"},
		{RunID: "other", ResultID: "other", Faithfulness: &low},
	}
	if err := env.DB.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	evalhandler.NewHandler(svc).RegisterRoutes(r, stubEvalAuth{})
	get := func(path string, dst any) {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/admin/eval"+path, nil)
		req.Header.Set("Authorization", "Bearer admin")
		r.ServeHTTP(w, req)
		var body struct {
			Code string
			Data json.RawMessage
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Code != "0000" {
			t.Fatalf("response %s", w.Body)
		}
		if err := json.Unmarshal(body.Data, dst); err != nil {
			t.Fatal(err)
		}
	}
	var page eval.PageResponse[eval.ResultResponse]
	get("/runs/run/results?lowScoreOnly=true&size=2&page=2", &page)
	if page.Total != 4 || len(page.Items) != 2 || page.Items[0].ResultID != "evidence" || page.Items[1].ResultID != "failed" {
		t.Fatalf("filtered %+v", page)
	}
	var detail map[string]json.RawMessage
	get("/results/low", &detail)
	fields := map[string]string{
		"agentTrace": `[{"tool":"search"}]`, "metricDetails": `{"judge":"ok"}`, "errors": "{}",
		"usedSourceIds": "[]", "missingEvidence": "[]", "rewrittenQueries": "[]", "routingMatched": "null",
		"faithfulness": "null", "responseRelevancy": "null", "contextPrecision": "null", "contextRecall": "null", "factualCorrectness": "0.59",
	}
	for k, v := range fields {
		if string(detail[k]) != v {
			t.Errorf("%s = %s, want %s", k, detail[k], v)
		}
	}
	var snippets []eval.ContextSnippet
	if err := json.Unmarshal(detail["retrievedContexts"], &snippets); err != nil || len(snippets) != 1 || snippets[0].DocID != "doc" {
		t.Errorf("contexts %s", detail["retrievedContexts"])
	}
}
