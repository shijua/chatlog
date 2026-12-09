package http

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/sjzar/chatlog/internal/wechatdb/folded"
)

func TestFoldedRejectsFilteringAndPagination(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, raw := range []string{"?limit=1", "?offset=0", "?keyword=a", "?exclude_talker=a", "?format=csv", "?format=json&format=json", "?format=%zz"} {
		r := gin.New()
		r.GET("/api/v1/folded", foldedHandler(func(context.Context) (*folded.Result, error) {
			t.Fatal("invalid query reached database")
			return nil, nil
		}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/folded"+raw, nil))
		if w.Code != 400 {
			t.Fatalf("%s: status=%d", raw, w.Code)
		}
	}
}

func TestFoldedResponseAndSafeErrors(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
	}{{nil, 200}, {folded.ErrUnsupported, 501}, {errors.New("private database detail"), 500}} {
		r := gin.New()
		r.GET("/api/v1/folded", foldedHandler(func(context.Context) (*folded.Result, error) {
			return &folded.Result{Items: []folded.Item{}}, tc.err
		}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/folded?format=json", nil))
		if w.Code != tc.status || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("status=%d", w.Code)
		}
		if strings.Contains(w.Body.String(), "private database detail") {
			t.Fatal("database details leaked")
		}
		if tc.status == 200 && !strings.Contains(w.Body.String(), `"items":[]`) {
			t.Fatal("empty list must be explicit")
		}
	}
}
