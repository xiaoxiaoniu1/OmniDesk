package eval

import (
	"encoding/json"
	"strconv"
	"testing"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

func TestPagedSummaryEqualsInMemoryReport(t *testing.T) {
	env := testutil.NewEnv(t)
	rows := make([]model.RagEvalResult, 517)
	for i := range rows {
		score := float64(i%11) / 10
		matched := i%3 == 0
		r := &rows[i]
		r.RunID = "large"
		r.ResultID = strconv.Itoa(i)
		r.ElapsedMs = int64(517 - i)
		r.ActualChannel = ChannelRAGDoc
		r.RoutingMatched = &matched
		if i%2 == 0 {
			r.Faithfulness = &score
			r.ReferenceAnswer = "reference"
			r.RerankStatus = "RERANKED"
			r.SourceEvidencePassed = &matched
		} else {
			r.ActualChannel = ChannelFAQDirect
			r.ErrorsJSON = `{"faithfulness":"timeout"}`
			r.ResponseRelevancy = &score
			r.ReviewStatus = "MANUAL"
		}
	}
	if err := env.DB.CreateInBatches(rows, 32).Error; err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(SummarizeResults(rows))
	if err != nil {
		t.Fatal(err)
	}
	got, err := summarizeRun(env.DB, "large")
	if err != nil || string(got) != string(want) {
		t.Fatalf("paged %s %v, want %s", got, err, want)
	}
}
