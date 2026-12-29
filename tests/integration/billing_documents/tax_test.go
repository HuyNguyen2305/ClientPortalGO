//go:build integration

package billing_documents_test

import (
	"fmt"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"clientportal/internal/app"
	"clientportal/internal/config"
	"clientportal/internal/dto"
	"clientportal/internal/model"
	"clientportal/tests/integration/testapp"
)

func TestSalesTax(t *testing.T) {
	rate, err := model.ParseTaxRate("8.25")
	require.NoError(t, err)
	a := testapp.NewWithTax(t, rate)
	post := func(path string, customer int64, body any, want int) dto.DocumentResponse {
		t.Helper()
		rec := a.Do(t, http.MethodPost, path, customer, body)
		require.Equal(t, want, rec.Code, rec.Body.String())
		return testapp.Decode[dto.DocumentResponse](t, rec)
	}
	money := func(d dto.DocumentResponse) []int64 { return []int64{d.SubtotalCents, d.TaxCents, d.TotalCents} }
	c := testapp.Decode[dto.CustomerResponse](t, a.Do(t, http.MethodPost, "/api/v1/customers", 0, map[string]any{"name": "Ann"})).ID
	loc := testapp.Decode[dto.LocationResponse](t, a.Do(t, http.MethodPost, "/api/v1/locations", c,
		map[string]any{"street": "1 Main St", "city": "Austin", "state": "TX", "postal_code": "78701"})).ID
	doc := func(cents int64) map[string]any {
		return map[string]any{"title": "Service", "location_id": loc, "document_date": "2026-12-10",
			"items": []map[string]any{{"name": "Visit", "quantity": 1, "unit_price_cents": cents}}}
	}

	est := post("/api/v1/estimates", c, doc(10000), http.StatusCreated)
	assert.Equal(t, []int64{10000, 825, 10825}, money(est))
	rec := a.Do(t, http.MethodPut, fmt.Sprintf("/api/v1/estimates/%d", est.ID), c, doc(9000))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []int64{9000, 743, 9743}, money(testapp.Decode[dto.DocumentResponse](t, rec)), "an edited draft is taxed again")

	// The rate changes before the estimate becomes an invoice: the customer pays the price they accepted.
	path := fmt.Sprintf("/api/v1/estimates/%d", est.ID)
	post(path+"/send", c, nil, http.StatusOK)
	post(path+"/accept", c, nil, http.StatusOK)
	a.Handler = app.New(a.Pool, config.Config{AdminAPIKey: testapp.AdminKey, QueryTimeout: 5 * time.Second, SessionTTL: time.Hour,
		Hours: testapp.Hours, MaxLiveBookings: 3, TaxRate: 2 * rate}, slog.New(slog.DiscardHandler), nil, a.Mailer, nil)
	inv := post(path+"/convert", c, nil, http.StatusCreated)
	assert.Equal(t, []int64{9000, 743, 9743}, money(inv))

	edit := func(title string, cents int64) dto.DocumentResponse {
		t.Helper()
		body := doc(cents)
		body["title"] = title
		rec := a.Do(t, http.MethodPut, fmt.Sprintf("/api/v1/invoices/%d", inv.ID), c, body)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		return testapp.Decode[dto.DocumentResponse](t, rec)
	}
	assert.Equal(t, []int64{9000, 743, 9743}, money(edit("Fixed typo", 9000)), "the accepted price keeps its tax")
	assert.Equal(t, []int64{10000, 1650, 11650}, money(edit("More work", 10000)), "a new price is taxed at the current rate")
	inv = post("/api/v1/invoices", c, doc(9000), http.StatusCreated)
	require.Equal(t, []int64{9000, 1485, 10485}, money(inv))

	path = fmt.Sprintf("/api/v1/invoices/%d", inv.ID)
	post(path+"/send", c, nil, http.StatusOK)
	assert.Equal(t, model.StatusPartiallyPaid, model.Status(post(path+"/payments", c, map[string]any{"amount_cents": 9000}, http.StatusCreated).Status))
	paid := post(path+"/payments", c, map[string]any{"amount_cents": 1485}, http.StatusCreated)
	assert.Equal(t, model.StatusPaid, model.Status(paid.Status), "the tax is part of what is due")
}

func TestABookingsEstimateIsTaxed(t *testing.T) {
	rate, err := model.ParseTaxRate("8.25")
	require.NoError(t, err)
	a := testapp.NewWithTax(t, rate)
	svc := testapp.Decode[dto.ServiceResponse](t, a.Do(t, http.MethodPost, "/api/v1/services", 0, map[string]any{"name": "Visit", "duration_minutes": 30, "price_cents": 10000})).ID
	c := testapp.Decode[dto.CustomerResponse](t, a.Do(t, http.MethodPost, "/api/v1/customers", 0, map[string]any{"name": "Ann"})).ID
	loc := testapp.Decode[dto.LocationResponse](t, a.Do(t, http.MethodPost, "/api/v1/locations", c,
		map[string]any{"street": "1 Main St", "city": "Austin", "state": "TX", "postal_code": "78701"})).ID
	day, _ := testapp.Hours.BookableRange(time.Now())
	rec := a.Do(t, http.MethodPost, "/api/v1/bookings", c, map[string]any{"service_id": svc, "location_id": loc, "date": day.Format(time.DateOnly), "time": "09:00"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.EqualValues(t, 10825, testapp.Decode[dto.BookingResponse](t, rec).Estimate.TotalCents)
}
