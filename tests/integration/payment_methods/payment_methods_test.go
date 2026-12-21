//go:build integration

package payment_methods_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"clientportal/internal/dto"
	"clientportal/internal/model"
	"clientportal/tests/integration/testapp"
)

func newCustomer(t *testing.T, app *testapp.App, name string) int64 {
	t.Helper()
	rec := app.Do(t, http.MethodPost, "/api/v1/customers", 0, map[string]any{"name": name})
	require.Equal(t, http.StatusCreated, rec.Code)
	return testapp.Decode[dto.CustomerResponse](t, rec).ID
}

func TestPaymentMethods(t *testing.T) {
	app := testapp.New(t)
	a := newCustomer(t, app, "A")
	b := newCustomer(t, app, "B")
	const base = "/api/v1/payment-methods"

	t.Run("no cards before any setup", func(t *testing.T) {
		rec := app.Do(t, http.MethodGet, base, a, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Empty(t, testapp.Decode[dto.Page[dto.CardResponse]](t, rec).Data)
	})

	t.Run("setup intent links the gateway customer once", func(t *testing.T) {
		for range 2 {
			rec := app.Do(t, http.MethodPost, base+"/setup-intent", a, nil)
			require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
			assert.Equal(t, fmt.Sprintf("seti_secret_cus_%d", a), testapp.Decode[dto.SetupIntentResponse](t, rec).ClientSecret)
		}
		var sid string
		require.NoError(t, app.Pool.QueryRow(t.Context(),
			`SELECT stripe_customer_id FROM customers WHERE id = $1`, a).Scan(&sid))
		assert.Equal(t, fmt.Sprintf("cus_%d", a), sid)
	})

	gidA := fmt.Sprintf("cus_%d", a)
	app.Gateway.Cards[gidA] = []model.Card{{ID: "pm_1", Brand: "visa", Last4: "4242", ExpMonth: 12, ExpYear: 2030}}

	t.Run("lists the card", func(t *testing.T) {
		rec := app.Do(t, http.MethodGet, base, a, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, []dto.CardResponse{{ID: "pm_1", Brand: "visa", Last4: "4242", ExpMonth: 12, ExpYear: 2030}},
			testapp.Decode[dto.Page[dto.CardResponse]](t, rec).Data)
	})

	t.Run("another customer cannot remove it", func(t *testing.T) {
		assert.Equal(t, http.StatusNotFound, app.Do(t, http.MethodDelete, base+"/pm_1", b, nil).Code)
		assert.Len(t, app.Gateway.Cards[gidA], 1)
	})

	t.Run("owner removes it", func(t *testing.T) {
		assert.Equal(t, http.StatusNoContent, app.Do(t, http.MethodDelete, base+"/pm_1", a, nil).Code)
		assert.Empty(t, app.Gateway.Cards[gidA])
		assert.Equal(t, http.StatusNotFound, app.Do(t, http.MethodDelete, base+"/pm_1", a, nil).Code)
	})

	t.Run("needs a customer", func(t *testing.T) {
		assert.GreaterOrEqual(t, app.Do(t, http.MethodGet, base, 0, nil).Code, 400)
	})
}

// openInvoice creates a $65.00 invoice for the customer and sends it, so it is open.
func openInvoice(t *testing.T, app *testapp.App, customer int64) int64 {
	t.Helper()
	loc := app.Do(t, http.MethodPost, "/api/v1/locations", customer, map[string]any{
		"street": "West Loop 1604 South", "city": "San Antonio", "state": "TX", "postal_code": "12341",
	})
	require.Equal(t, http.StatusCreated, loc.Code, loc.Body.String())
	rec := app.Do(t, http.MethodPost, "/api/v1/invoices", customer, map[string]any{
		"location_id": testapp.Decode[dto.LocationResponse](t, loc).ID, "title": "Bi-Monthly Service", "document_date": "2026-11-01",
		"items": []map[string]any{{"name": "Service", "description": "General maintenance", "quantity": 1, "unit_price_cents": 6500}},
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	id := testapp.Decode[dto.DocumentResponse](t, rec).ID
	require.Equal(t, http.StatusOK, app.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/invoices/%d/send", id), customer, nil).Code)
	return id
}

func TestPayInvoice(t *testing.T) {
	app := testapp.New(t)
	a := newCustomer(t, app, "A")
	b := newCustomer(t, app, "B")
	app.Gateway.Cards[fmt.Sprintf("cus_%d", a)] = []model.Card{{ID: "pm_1", Brand: "visa", Last4: "4242"}}
	require.Equal(t, http.StatusCreated, app.Do(t, http.MethodPost, "/api/v1/payment-methods/setup-intent", a, nil).Code)
	invoice := openInvoice(t, app, a)
	path := fmt.Sprintf("/api/v1/invoices/%d/pay", invoice)
	pay := func(customer int64, card, key string) int {
		headers := map[string]string{}
		if key != "" {
			headers["Idempotency-Key"] = key
		}
		return app.DoWith(t, http.MethodPost, path, customer, map[string]any{"payment_method_id": card}, headers).Code
	}
	payments := func() int {
		var n int
		require.NoError(t, app.Pool.QueryRow(t.Context(), `SELECT count(*) FROM payments WHERE billing_document_id = $1`, invoice).Scan(&n))
		return n
	}

	t.Run("needs an idempotency key", func(t *testing.T) {
		assert.Equal(t, http.StatusBadRequest, pay(a, "pm_1", ""))
	})

	t.Run("a decline is 402 and changes nothing", func(t *testing.T) {
		app.Gateway.Decline = true
		defer func() { app.Gateway.Decline = false }()
		assert.Equal(t, http.StatusPaymentRequired, pay(a, "pm_1", "k-declined"))
		assert.Zero(t, payments())
	})

	t.Run("another customer cannot pay it, or use the card", func(t *testing.T) {
		assert.Equal(t, http.StatusNotFound, pay(b, "pm_1", "k-b"))
		assert.Empty(t, app.Gateway.Charges)
	})

	t.Run("pays the balance once, even when retried", func(t *testing.T) {
		for range 2 {
			rec := app.DoWith(t, http.MethodPost, path, a, map[string]any{"payment_method_id": "pm_1"},
				map[string]string{"Idempotency-Key": "k-1"})
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			doc := testapp.Decode[dto.DocumentResponse](t, rec)
			assert.Equal(t, "paid", doc.Status)
			assert.EqualValues(t, 0, *doc.BalanceDueCents)
		}
		assert.Equal(t, map[string]int64{fmt.Sprintf("invoice-%d-6500-k-1", invoice): 6500}, app.Gateway.Charges)
		assert.Equal(t, 1, payments())
		var method, brand, last4 string
		require.NoError(t, app.Pool.QueryRow(t.Context(),
			`SELECT method, card_brand, card_last4 FROM payments WHERE billing_document_id = $1`, invoice).Scan(&method, &brand, &last4))
		assert.Equal(t, []string{"card", "visa", "4242"}, []string{method, brand, last4}, "the card is recorded for reports")
	})

	t.Run("a paid invoice is a conflict", func(t *testing.T) {
		assert.Equal(t, http.StatusConflict, pay(a, "pm_1", "k-2"))
	})
}

// A card whose bank wants the cardholder: pay answers 402 with what the browser confirms, nothing is booked until the
// confirm call, and only the customer's own succeeded intent for this invoice is booked.
func TestPayInvoiceNeedingBankConfirmation(t *testing.T) {
	app := testapp.New(t)
	a := newCustomer(t, app, "A")
	b := newCustomer(t, app, "B")
	app.Gateway.Cards[fmt.Sprintf("cus_%d", a)] = []model.Card{{ID: "pm_1", Brand: "visa", Last4: "4242"}}
	require.Equal(t, http.StatusCreated, app.Do(t, http.MethodPost, "/api/v1/payment-methods/setup-intent", a, nil).Code)
	invoice := openInvoice(t, app, a)
	other := openInvoice(t, app, a)
	payPath := fmt.Sprintf("/api/v1/invoices/%d/pay", invoice)
	confirm := func(customer, id int64, intent string) *httptest.ResponseRecorder {
		return app.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/invoices/%d/pay/confirm", id), customer,
			map[string]any{"payment_intent_id": intent})
	}
	payments := func(id int64) int {
		var n int
		require.NoError(t, app.Pool.QueryRow(t.Context(), `SELECT count(*) FROM payments WHERE billing_document_id = $1`, id).Scan(&n))
		return n
	}

	app.Gateway.NeedAction = true
	rec := app.DoWith(t, http.MethodPost, payPath, a, map[string]any{"payment_method_id": "pm_1"}, map[string]string{"Idempotency-Key": "k-3ds"})
	app.Gateway.NeedAction = false
	require.Equal(t, http.StatusPaymentRequired, rec.Code, rec.Body.String())
	body := testapp.Decode[dto.ErrorResponse](t, rec).Error
	assert.Equal(t, "action_required", body.Code)
	require.NotEmpty(t, body.PaymentIntentID)
	assert.NotEmpty(t, body.ClientSecret)
	assert.Zero(t, payments(invoice), "nothing is booked before the bank confirms")

	t.Run("an intent the cardholder has not confirmed is not booked", func(t *testing.T) {
		assert.Equal(t, http.StatusPaymentRequired, confirm(a, invoice, body.PaymentIntentID).Code)
		assert.Zero(t, payments(invoice))
	})

	app.Gateway.Authenticate(body.PaymentIntentID)

	t.Run("another customer cannot book it", func(t *testing.T) {
		assert.Equal(t, http.StatusNotFound, confirm(b, invoice, body.PaymentIntentID).Code)
	})

	t.Run("it cannot be booked on another invoice", func(t *testing.T) {
		assert.Equal(t, http.StatusNotFound, confirm(a, other, body.PaymentIntentID).Code)
		assert.Zero(t, payments(other))
	})

	t.Run("books the payment once, even when retried", func(t *testing.T) {
		for range 2 {
			rec := confirm(a, invoice, body.PaymentIntentID)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			doc := testapp.Decode[dto.DocumentResponse](t, rec)
			assert.Equal(t, "paid", doc.Status)
			assert.EqualValues(t, 0, *doc.BalanceDueCents)
		}
		assert.Equal(t, 1, payments(invoice))
		var method, last4 string
		require.NoError(t, app.Pool.QueryRow(t.Context(),
			`SELECT method, card_last4 FROM payments WHERE billing_document_id = $1`, invoice).Scan(&method, &last4))
		assert.Equal(t, []string{"card", "4242"}, []string{method, last4})
	})
}

// Stripe tells us a charge succeeded: a 3-D Secure payment is booked even when the customer never calls confirm.
func TestStripeWebhookBooksConfirmedPayments(t *testing.T) {
	app := testapp.New(t)
	a := newCustomer(t, app, "A")
	app.Gateway.Cards[fmt.Sprintf("cus_%d", a)] = []model.Card{{ID: "pm_1", Brand: "visa", Last4: "4242"}}
	require.Equal(t, http.StatusCreated, app.Do(t, http.MethodPost, "/api/v1/payment-methods/setup-intent", a, nil).Code)
	invoice := openInvoice(t, app, a)

	app.Gateway.NeedAction = true
	rec := app.DoWith(t, http.MethodPost, fmt.Sprintf("/api/v1/invoices/%d/pay", invoice), a,
		map[string]any{"payment_method_id": "pm_1"}, map[string]string{"Idempotency-Key": "k-hook"})
	app.Gateway.NeedAction = false
	require.Equal(t, http.StatusPaymentRequired, rec.Code)
	intent := testapp.Decode[dto.ErrorResponse](t, rec).Error.PaymentIntentID
	app.Gateway.Authenticate(intent)

	payments := func() int {
		var n int
		require.NoError(t, app.Pool.QueryRow(t.Context(), `SELECT count(*) FROM payments WHERE billing_document_id = $1`, invoice).Scan(&n))
		return n
	}
	event := func(typ, customer, invoiceMeta string) string {
		return fmt.Sprintf(`{"id":"evt_1","type":%q,"data":{"object":{"id":%q,"customer":%q,"metadata":{"invoice_id":%q}}}}`,
			typ, intent, customer, invoiceMeta)
	}
	now := time.Now()
	gid := fmt.Sprintf("cus_%d", a)
	send := func(body string) int {
		return app.SignedWebhook(t, testapp.WebhookSecret, now, body).Code
	}

	t.Run("a bad signature is refused and books nothing", func(t *testing.T) {
		body := event("payment_intent.succeeded", gid, fmt.Sprint(invoice))
		assert.Equal(t, http.StatusBadRequest, app.SignedWebhook(t, "whsec_wrong", now, body).Code)
		assert.Equal(t, http.StatusBadRequest, app.SignedWebhook(t, testapp.WebhookSecret, now.Add(-time.Hour), body).Code, "a stale timestamp")
		assert.Zero(t, payments())
	})

	t.Run("other events, and intents that are not ours, are acknowledged and ignored", func(t *testing.T) {
		assert.Equal(t, http.StatusOK, send(event("charge.dispute.created", gid, fmt.Sprint(invoice))), "disputes are only logged")
		assert.Equal(t, http.StatusOK, send(event("payment_intent.succeeded", gid, "")), "no invoice metadata")
		assert.Equal(t, http.StatusOK, send(event("payment_intent.succeeded", "cus_stranger", fmt.Sprint(invoice))), "a Stripe customer we do not know")
		assert.Equal(t, http.StatusOK, send(event("payment_intent.succeeded", gid, "999999")), "an invoice that is not theirs")
		assert.Zero(t, payments())
	})

	t.Run("books the payment once, however often Stripe sends it", func(t *testing.T) {
		for range 2 {
			assert.Equal(t, http.StatusOK, send(event("payment_intent.succeeded", gid, fmt.Sprint(invoice))))
		}
		assert.Equal(t, 1, payments())
		var status string
		require.NoError(t, app.Pool.QueryRow(t.Context(), `SELECT status FROM billing_documents WHERE id = $1`, invoice).Scan(&status))
		assert.Equal(t, "paid", status)
	})

	t.Run("the customer's own confirm afterwards changes nothing", func(t *testing.T) {
		rec := app.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/invoices/%d/pay/confirm", invoice), a, map[string]any{"payment_intent_id": intent})
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, 1, payments())
	})
}

// Failed attempts are kept as payments that never count, and a refund made at Stripe reopens the invoice.
func TestStripeWebhookRecordsFailedAndRefundedPayments(t *testing.T) {
	app := testapp.New(t)
	a := newCustomer(t, app, "A")
	gid := fmt.Sprintf("cus_%d", a)
	app.Gateway.Cards[gid] = []model.Card{{ID: "pm_1", Brand: "visa", Last4: "4242"}}
	require.Equal(t, http.StatusCreated, app.Do(t, http.MethodPost, "/api/v1/payment-methods/setup-intent", a, nil).Code)
	invoice := openInvoice(t, app, a)

	send := func(typ string, object map[string]any) int {
		body, err := json.Marshal(map[string]any{"id": "evt_1", "type": typ, "data": map[string]any{"object": object}})
		require.NoError(t, err)
		return app.SignedWebhook(t, testapp.WebhookSecret, time.Now(), string(body)).Code
	}
	failed := func(intent, code string) int {
		return send("payment_intent.payment_failed", map[string]any{
			"id": intent, "customer": gid, "amount": 6500, "payment_method": "pm_1",
			"metadata": map[string]string{"invoice_id": fmt.Sprint(invoice)}, "last_payment_error": map[string]string{"code": code},
		})
	}
	refunded := func(intent string, cents int64) int {
		return send("charge.refunded", map[string]any{"id": "ch_1", "payment_intent": intent, "amount_refunded": cents})
	}
	rows := func() []string {
		r, err := app.Pool.Query(t.Context(), `SELECT status || ':' || COALESCE(card_last4, '') FROM payments WHERE billing_document_id = $1 ORDER BY id`, invoice)
		require.NoError(t, err)
		defer r.Close()
		var out []string
		for r.Next() {
			var s string
			require.NoError(t, r.Scan(&s))
			out = append(out, s)
		}
		return out
	}
	invoiceState := func() (status string, paid int64) {
		require.NoError(t, app.Pool.QueryRow(t.Context(), `SELECT status, amount_paid_cents FROM billing_documents WHERE id = $1`, invoice).Scan(&status, &paid))
		return status, paid
	}

	t.Run("a failed attempt is kept once and does not touch the invoice", func(t *testing.T) {
		for range 2 {
			assert.Equal(t, http.StatusOK, failed("pi_declined", "card_declined"))
		}
		assert.Equal(t, []string{"failed:4242"}, rows())
		status, paid := invoiceState()
		assert.Equal(t, "open", status)
		assert.Zero(t, paid)
	})

	t.Run("a card that only needs the bank is not a failure", func(t *testing.T) {
		assert.Equal(t, http.StatusOK, failed("pi_3ds", "authentication_required"))
		assert.Equal(t, []string{"failed:4242"}, rows())
	})

	rec := app.DoWith(t, http.MethodPost, fmt.Sprintf("/api/v1/invoices/%d/pay", invoice), a,
		map[string]any{"payment_method_id": "pm_1"}, map[string]string{"Idempotency-Key": "k-pay"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	intent := fmt.Sprintf("pi_invoice-%d-6500-k-pay", invoice)

	t.Run("a partial refund is left to staff", func(t *testing.T) {
		assert.Equal(t, http.StatusOK, refunded(intent, 1000))
		status, paid := invoiceState()
		assert.Equal(t, "paid", status)
		assert.EqualValues(t, 6500, paid)
	})

	t.Run("a refund of a charge that is not ours is ignored", func(t *testing.T) {
		assert.Equal(t, http.StatusOK, refunded("pi_stranger", 6500))
		status, _ := invoiceState()
		assert.Equal(t, "paid", status)
	})

	t.Run("a full refund reopens the balance, once", func(t *testing.T) {
		for range 2 {
			assert.Equal(t, http.StatusOK, refunded(intent, 6500))
		}
		status, paid := invoiceState()
		assert.Equal(t, "open", status)
		assert.Zero(t, paid)
		assert.Equal(t, []string{"failed:4242", "refunded:4242"}, rows())
	})

	t.Run("the payments list shows every status", func(t *testing.T) {
		list := app.Do(t, http.MethodGet, fmt.Sprintf("/api/v1/invoices/%d/payments", invoice), a, nil)
		require.Equal(t, http.StatusOK, list.Code, list.Body.String())
		var got []string
		for _, p := range testapp.Decode[dto.Page[dto.PaymentResponse]](t, list).Data {
			got = append(got, p.Status)
		}
		assert.ElementsMatch(t, []string{"failed", "refunded"}, got)
	})

	t.Run("the invoice can be paid again after the refund", func(t *testing.T) {
		rec := app.DoWith(t, http.MethodPost, fmt.Sprintf("/api/v1/invoices/%d/pay", invoice), a,
			map[string]any{"payment_method_id": "pm_1"}, map[string]string{"Idempotency-Key": "k-pay-2"})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		status, paid := invoiceState()
		assert.Equal(t, "paid", status)
		assert.EqualValues(t, 6500, paid)
	})
}
