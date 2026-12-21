package eval_test

import (
	"context"
	"math"
	"testing"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/eval"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

func TestSummaryNullScoresPerChannelAndPercentiles(t *testing.T) {
	zero, one, yes, no := 0.0, 1.0, true, false
	summary := eval.SummarizeResults([]model.RagEvalResult{
		{ActualChannel: eval.ChannelRAGDoc, Faithfulness: &zero, ElapsedMs: 100, RoutingMatched: &yes, SourceEvidencePassed: &no},
		{ActualChannel: eval.ChannelFAQDirect, Faithfulness: &one, ElapsedMs: 10, RoutingMatched: &no},
		{ActualChannel: eval.ChannelRAGDoc, ElapsedMs: -1, ErrorsJSON: `{"faithfulness":"timeout"}`},
		{ElapsedMs: 50, ReviewStatus: "MANUAL"},
	})
	metrics := summary["metrics"].(map[string]any)
	f := metrics[eval.MetricFaithfulness].(map[string]any)
	empty := metrics[eval.MetricContextRecall].(map[string]any)
	if len(metrics) != 5 || f["scored"] != 2 || f["errors"] != 1 || f["mean"] != 0.5 || empty["mean"] != nil {
		t.Fatalf("metrics %v", metrics)
	}
	channels := summary["channelMetrics"].(map[string]map[string]float64)
	if len(channels) != 2 || len(channels[eval.ChannelRAGDoc]) != 1 || channels[eval.ChannelRAGDoc][eval.MetricFaithfulness] != 0 || channels[eval.ChannelFAQDirect][eval.MetricFaithfulness] != 1 {
		t.Fatalf("per-channel means %v", channels)
	}
	times := summary["elapsedMs"].(map[string]any)
	if times["p50"] != int64(50) || times["p95"] != int64(100) {
		t.Fatalf("percentiles %v", times)
	}
	if summary["routing"].(map[string]any)["accuracy"] != 0.5 || summary["sourceEvidence"].(map[string]any)["passRate"] != 0.0 || summary["manualReview"] != 1 {
		t.Fatalf("summary %+v", summary)
	}
	none := eval.SummarizeResults(nil)
	if none["elapsedMs"].(map[string]any)["p95"] != nil || none["routing"].(map[string]any)["accuracy"] != nil {
		t.Fatalf("empty sample %+v", none)
	}
}

func TestImportRoundTripAndPageBounds(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := eval.NewService(env.DB, nil, config.EvalConfig{}, nil, nil, nil)
	defer svc.Close()
	ctx := context.Background()
	ds, err := svc.CreateDataset(ctx, "import", "", "admin")
	if err != nil {
		t.Fatal(err)
	}
	cases := "\ufeff" + `{"id":"x","question":"one","doc_id":"d"}` + "\r\n\n" +
		`{"externalId":"x","question":"two","enabled":false,"evidence":["a"," b "]}` + "\ninvalid\n{}"
	imp, err := svc.ImportJSONL(ctx, ds.DatasetID, cases, `{"id":"x","reference":"answer"}`)
	if err != nil || imp.Created != 1 || imp.Updated != 1 || imp.TotalCount != 1 || imp.Skipped != 2 || imp.Errors[0] != "第 4 行 JSON 解析失败" {
		t.Fatalf("import %+v %v", imp, err)
	}
	imp, err = svc.ImportJSONL(ctx, ds.DatasetID, cases, "")
	if err != nil || imp.Created != 0 || imp.Updated != 2 || imp.TotalCount != 1 {
		t.Fatalf("reimport %+v %v", imp, err)
	}
	enabled := false
	page, err := svc.ListCases(ctx, ds.DatasetID, "two", "any", "answer", &enabled, 0, 1000)
	if err != nil || len(page.Items) != 1 || page.Page != 1 || page.Size != 100 || page.Total != 1 {
		t.Fatalf("page %+v %v", page, err)
	}
	row := page.Items[0]
	if row.Enabled || row.ReferenceAnswer != "answer" || row.GoldenDocID != "" || row.Question != "two" || len(row.Evidence) != 2 || row.Evidence[1] != "b" {
		t.Fatalf("updated row %+v", row)
	}
	beyond, err := svc.ListCases(ctx, ds.DatasetID, "", "", "", nil, math.MaxInt, 100)
	if err != nil || beyond.Items == nil || len(beyond.Items) != 0 || beyond.Total != 1 {
		t.Fatalf("beyond %+v %v", beyond, err)
	}
	if err := svc.DeleteCase(ctx, row.CaseID); err != nil {
		t.Fatal(err)
	}
	sets, err := svc.ListDatasets(ctx)
	if err != nil || len(sets) != 1 || sets[0].CaseCount != 0 {
		t.Fatalf("count %+v %v", sets, err)
	}
}

func TestConcurrentImportSameExternalID(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := eval.NewService(env.DB, nil, config.EvalConfig{}, nil, nil, nil)
	defer svc.Close()
	ctx := context.Background()
	ds, err := svc.CreateDataset(ctx, "concurrent", "", "admin")
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 8)
	for range cap(results) {
		go func() {
			_, err := svc.ImportJSONL(ctx, ds.DatasetID, `{"id":"same","question":"item"}`, "")
			results <- err
		}()
	}
	for range cap(results) {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	page, err := svc.ListCases(ctx, ds.DatasetID, "", "", "", nil, 1, 20)
	if err != nil || page.Total != 1 || len(page.Items) != 1 {
		t.Fatalf("cases %+v %v", page, err)
	}
}
