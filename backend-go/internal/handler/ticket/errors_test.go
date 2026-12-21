package ticket_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	tickethandler "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/handler/ticket"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/response"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
)

type accessVerifier struct{ stubStaffVerifier }

func (v accessVerifier) VerifyAdminAccessToken(ctx context.Context, token string) (*port.AdminIdentity, error) {
	if token == "denied" {
		return nil, errcode.Forbidden("")
	}
	return v.stubStaffVerifier.VerifyAdminAccessToken(ctx, token)
}

func TestTicketRouteErrors(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	tickethandler.NewHandler(nil).RegisterRoutes(r, accessVerifier{})
	for _, tc := range []struct {
		method, path, bearer string
		status               int
		code                 string
	}{
		{"GET", "", "", 401, "B0002"},
		{"GET", "/23", "unknown", 401, "B0002"},
		{"GET", "/23", "denied", 403, "B0004"},
		{"POST", "/23/handle", "denied", 403, "B0004"},
		{"GET", "/0", "staff-token", 200, "B0001"},
		{"POST", "/12.1/handle", "staff-token", 200, "B0001"},
		{"POST", "/12/handle", "staff-token", 200, "B0001"},
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, "/api/admin/tickets"+tc.path, strings.NewReader("{"))
		if tc.bearer != "" {
			req.Header.Set("Authorization", "Bearer "+tc.bearer)
		}
		r.ServeHTTP(w, req)
		var body response.Body
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != tc.status || body.Code != tc.code || body.Data != nil {
			t.Errorf("%s %s: HTTP %d code %s err %v", tc.method, tc.path, w.Code, body.Code, err)
		}
	}
}
