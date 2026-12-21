// Package handler binds HTTP requests, calls services and writes responses.
package handler

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"

	"clientportal/internal/dto"
	"clientportal/internal/model"
)

// RespondError is the only place that maps an error to an HTTP status and error body.
func RespondError(c *gin.Context, err error) {
	status, code, msg := http.StatusInternalServerError, "internal", "internal server error"
	var action *model.ActionRequired
	switch {
	case errors.Is(err, model.ErrValidation):
		status, code, msg = http.StatusBadRequest, "invalid_request", err.Error()
	case errors.Is(err, model.ErrUnauthorized):
		status, code, msg = http.StatusUnauthorized, "unauthorized", err.Error()
	case errors.Is(err, model.ErrTooManyRequests):
		status, code, msg = http.StatusTooManyRequests, "too_many_requests", err.Error()
	case errors.Is(err, model.ErrNotFound):
		// Not the wrapped chain: it names internal operations and row IDs.
		status, code, msg = http.StatusNotFound, "not_found", model.ErrNotFound.Error()
	case errors.As(err, &action):
		// Before ErrPaymentFailed, which an ActionRequired also matches.
		c.AbortWithStatusJSON(http.StatusPaymentRequired, dto.ErrorResponse{Error: dto.ErrorBody{Code: "action_required",
			Message: action.Error(), PaymentIntentID: action.IntentID, ClientSecret: action.ClientSecret}})
		return
	case errors.Is(err, model.ErrPaymentFailed):
		status, code, msg = http.StatusPaymentRequired, "payment_failed", err.Error()
	case errors.Is(err, model.ErrConflict):
		status, code, msg = http.StatusConflict, "conflict", err.Error()
	default:
		slog.ErrorContext(c.Request.Context(), "request failed",
			"method", c.Request.Method, "path", c.FullPath(), "err", err)
	}
	c.AbortWithStatusJSON(status, dto.ErrorResponse{Error: dto.ErrorBody{Code: code, Message: msg}})
}
