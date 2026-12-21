package handler

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"clientportal/internal/dto"
	"clientportal/internal/middleware"
	"clientportal/internal/service"
)

type visitHandler struct {
	svc service.VisitLister
}

// list answers with the customer's newest 100 jobs; unlike the other lists it has no next_cursor (see Client.Visits).
func (h visitHandler) list(c *gin.Context) {
	visits, err := h.svc.Visits(c.Request.Context(), middleware.CustomerID(c))
	if err != nil {
		RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, dto.Page[dto.VisitResponse]{Data: dto.MapSlice(visits, dto.FromVisit)})
}
