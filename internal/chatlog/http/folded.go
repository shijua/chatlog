package http

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/gin-gonic/gin"
	"github.com/sjzar/chatlog/internal/wechatdb/folded"
)

func (s *Service) handleFolded(c *gin.Context) {
	foldedHandler(s.db.GetFolded)(c)
}

func foldedHandler(query func(context.Context) (*folded.Result, error)) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		params, err := url.ParseQuery(c.Request.URL.RawQuery)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid query"})
			return
		}
		for key, values := range params {
			if key != "format" || len(values) != 1 || (values[0] != "" && values[0] != "json") {
				c.JSON(http.StatusBadRequest, gin.H{"error": "folded returns the complete list; only format=json is supported"})
				return
			}
		}
		result, err := query(c.Request.Context())
		if errors.Is(err, folded.ErrUnsupported) {
			c.JSON(http.StatusNotImplemented, gin.H{"error": folded.ErrUnsupported.Error()})
			return
		}
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "folded query failed; retry without replacing the previous list"})
			return
		}
		c.JSON(http.StatusOK, result)
	}
}
