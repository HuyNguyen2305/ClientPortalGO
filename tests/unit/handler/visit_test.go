package handler_test

import (
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	"clientportal/internal/handler"
	"clientportal/internal/model"
	"clientportal/internal/service"
	"clientportal/tests/unit/mocks"
)

func TestVisitHandler_List(t *testing.T) {
	router := func(t *testing.T, visits []model.Visit, err error) http.Handler {
		customers := mocks.NewMockCustomerRepository(t)
		customers.EXPECT().Get(mock.Anything, int64(1)).Return(model.Customer{ID: 1}, nil).Maybe()
		lister := mocks.NewMockVisitLister(t)
		lister.EXPECT().Visits(mock.Anything, int64(1)).Return(visits, err).Once()
		return handler.NewRouter(handler.Deps{
			Log: quietLog(), AdminKey: testAdminKey, Customers: service.NewCustomerService(customers),
			Auth: authAsCustomer1(t), Visits: lister,
		})
	}

	t.Run("maps every field of a visit", func(t *testing.T) {
		rec := sendAs(router(t, []model.Visit{{JobID: "j1", Service: "Weekly", Date: "2026-12-12", Time: "09:00", Minutes: 30, Status: "confirmed", Recurring: true}}, nil),
			http.MethodGet, "/api/v1/visits", "")
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.JSONEq(t, `{"data":[{"job_id":"j1","service":"Weekly","date":"2026-12-12","time":"09:00","minutes":30,"status":"confirmed","recurring":true}]}`, rec.Body.String())
	})
	t.Run("a service error is answered, not leaked", func(t *testing.T) {
		rec := sendAs(router(t, nil, errors.New("recurringjob is down")), http.MethodGet, "/api/v1/visits", "")
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.NotContains(t, rec.Body.String(), "recurringjob is down")
	})
}
