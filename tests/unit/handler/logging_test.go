package handler_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"

	"clientportal/internal/middleware"
)

func TestLogging(t *testing.T) {
	var buf bytes.Buffer
	r := gin.New()
	r.Use(middleware.Logging(slog.New(slog.NewTextHandler(&buf, nil))))
	r.POST("/things", func(c *gin.Context) { c.Status(http.StatusCreated) })

	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/things", nil))

	out := buf.String()
	assert.Contains(t, out, "method=POST")
	assert.Contains(t, out, "path=/things")
	assert.Contains(t, out, "status=201")
	assert.Contains(t, out, "duration=")
}
