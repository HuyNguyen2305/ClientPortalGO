package payment_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"clientportal/internal/model"
	"clientportal/internal/payment"
)

// stripeStub answers every request with status and body, and keeps the last request it saw.
func stripeStub(t *testing.T, status int, body string) (*payment.Stripe, *http.Request) {
	t.Helper()
	last := &http.Request{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, r.ParseForm()) // not require: a handler runs outside the test goroutine
		if last.URL == nil {             // keep the first request: Charge follows its POST with a GET
			*last = *r
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return payment.NewStripe("sk_test", srv.URL), last
}

func TestStripe_CreateCustomer(t *testing.T) {
	gw, req := stripeStub(t, 200, `{"id":"cus_1"}`)
	id, err := gw.CreateCustomer(context.Background(), 7)
	require.NoError(t, err)
	assert.Equal(t, "cus_1", id)
	assert.Equal(t, "/v1/customers", req.URL.Path)
	assert.Equal(t, "Bearer sk_test", req.Header.Get("Authorization"))
	assert.Equal(t, "customer-7", req.Header.Get("Idempotency-Key"))
	assert.Equal(t, "7", req.PostForm.Get("metadata[customer_id]"))
}

func TestStripe_CreateSetupIntent(t *testing.T) {
	gw, req := stripeStub(t, 200, `{"client_secret":"seti_secret"}`)
	secret, err := gw.CreateSetupIntent(context.Background(), "cus_1")
	require.NoError(t, err)
	assert.Equal(t, "seti_secret", secret)
	assert.Equal(t, "/v1/setup_intents", req.URL.Path)
	assert.Equal(t, "cus_1", req.PostForm.Get("customer"))
}

func TestStripe_ListCards(t *testing.T) {
	gw, req := stripeStub(t, 200, `{"data":[{"id":"pm_1","card":{"brand":"visa","last4":"4242","exp_month":12,"exp_year":2030}}]}`)
	cards, err := gw.ListCards(context.Background(), "cus_1")
	require.NoError(t, err)
	assert.Equal(t, []model.Card{{ID: "pm_1", Brand: "visa", Last4: "4242", ExpMonth: 12, ExpYear: 2030}}, cards)
	assert.Equal(t, http.MethodGet, req.Method)
	assert.Equal(t, "cus_1", req.URL.Query().Get("customer"))
	assert.Equal(t, "card", req.URL.Query().Get("type"))
	assert.Equal(t, "100", req.URL.Query().Get("limit"))
}

func TestStripe_ListCardsPagesThroughAllOfThem(t *testing.T) {
	var after []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		after = append(after, r.URL.Query().Get("starting_after"))
		switch r.URL.Query().Get("starting_after") {
		case "":
			_, _ = w.Write([]byte(`{"data":[{"id":"pm_1","card":{"brand":"visa","last4":"1111"}},{"id":"pm_2","card":{"brand":"visa","last4":"2222"}}],"has_more":true}`))
		case "pm_2":
			_, _ = w.Write([]byte(`{"data":[{"id":"pm_3","card":{"brand":"amex","last4":"3333"}}],"has_more":false}`))
		default:
			t.Errorf("unexpected cursor %q", r.URL.Query().Get("starting_after"))
		}
	}))
	t.Cleanup(srv.Close)
	cards, err := payment.NewStripe("sk_test", srv.URL).ListCards(context.Background(), "cus_1")
	require.NoError(t, err)
	var ids []string
	for _, c := range cards {
		ids = append(ids, c.ID)
	}
	assert.Equal(t, []string{"pm_1", "pm_2", "pm_3"}, ids)
	assert.Equal(t, []string{"", "pm_2"}, after, "the second page starts after the last card of the first")
}

func TestStripe_ListCardsStopsAtThePageCap(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"data":[{"id":"pm_` + strconv.Itoa(calls) + `","card":{}}],"has_more":true}`))
	}))
	t.Cleanup(srv.Close)
	cards, err := payment.NewStripe("sk_test", srv.URL).ListCards(context.Background(), "cus_1")
	require.NoError(t, err)
	assert.Equal(t, 10, calls, "a stream that never ends is cut off")
	assert.Len(t, cards, 10)
}

func TestStripe_ListCardsFailsWhenALaterPageFails(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls == 2 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"pm_1","card":{}}],"has_more":true}`))
	}))
	t.Cleanup(srv.Close)
	cards, err := payment.NewStripe("sk_test", srv.URL).ListCards(context.Background(), "cus_1")
	assert.Error(t, err, "half a list must not look like the whole list")
	assert.Nil(t, cards)
}

func TestStripe_ListCardsNoneIsEmptyNotNil(t *testing.T) {
	gw, _ := stripeStub(t, 200, `{"data":[]}`)
	cards, err := gw.ListCards(context.Background(), "cus_1")
	require.NoError(t, err)
	assert.NotNil(t, cards)
	assert.Empty(t, cards)
}

func TestStripe_DetachCard(t *testing.T) {
	gw, req := stripeStub(t, 200, `{}`)
	require.NoError(t, gw.DetachCard(context.Background(), "pm_1"))
	assert.Equal(t, "/v1/payment_methods/pm_1/detach", req.URL.Path)
}

func TestStripe_Charge(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		wantRef string
		wantErr error
	}{
		{"succeeded", 200, `{"id":"pi_1","status":"succeeded"}`, "pi_1", nil},
		{"needs bank confirmation", 200, `{"id":"pi_1","status":"requires_action","client_secret":"pi_1_secret"}`, "", model.ErrPaymentFailed},
		{"off-session charge that needs the cardholder", 402,
			`{"error":{"type":"card_error","code":"authentication_required","message":"authenticate","payment_intent":{"id":"pi_1","client_secret":"pi_1_secret"}}}`,
			"", model.ErrPaymentFailed},
		{"declined", 402, `{"error":{"type":"card_error","message":"Your card was declined."}}`, "", model.ErrPaymentFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gw, req := stripeStub(t, tt.status, tt.body)
			ref, err := gw.Charge(context.Background(), "cus_1", "pm_1", 5000, 9, "invoice-9-k")
			assert.Equal(t, tt.wantRef, ref)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
				if tt.status == 402 && strings.Contains(tt.body, "authentication_required") || strings.Contains(tt.body, "requires_action") {
					var action *model.ActionRequired
					require.ErrorAs(t, err, &action)
					assert.Equal(t, model.ActionRequired{IntentID: "pi_1", ClientSecret: "pi_1_secret"}, *action)
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "/v1/payment_intents", req.URL.Path)
			assert.Equal(t, "9", req.PostForm.Get("metadata[invoice_id]"))
			assert.Equal(t, "invoice-9-k", req.Header.Get("Idempotency-Key"))
			assert.Equal(t, "5000", req.PostForm.Get("amount"))
			assert.Equal(t, "usd", req.PostForm.Get("currency"))
			assert.Equal(t, "cus_1", req.PostForm.Get("customer"))
			assert.Equal(t, "pm_1", req.PostForm.Get("payment_method"))
			assert.Equal(t, "true", req.PostForm.Get("confirm"))
			assert.Equal(t, "true", req.PostForm.Get("off_session"))
		})
	}
}

func TestStripe_ChargeUsesTheConfiguredCurrency(t *testing.T) {
	for _, tt := range []struct{ name, set, want string }{{"default", "", "usd"}, {"configured", "eur", "eur"}} {
		t.Run(tt.name, func(t *testing.T) {
			gw, req := stripeStub(t, 200, `{"id":"pi_1","status":"succeeded"}`)
			_, err := gw.WithCurrency(tt.set).Charge(context.Background(), "cus_1", "pm_1", 5000, 9, "invoice-9-k")
			require.NoError(t, err)
			assert.Equal(t, tt.want, req.PostForm.Get("currency"))
		})
	}
}

// A retry under the same key makes Stripe replay the first charge answer, so Charge must read the intent fresh.
func TestStripe_ChargeRefusesAChargeThatWasRefunded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			assert.Equal(t, "/v1/payment_intents/pi_1", r.URL.Path)
			assert.Equal(t, "latest_charge", r.URL.Query().Get("expand[]"))
			_, _ = w.Write([]byte(`{"latest_charge":{"amount_refunded":5000}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"pi_1","status":"succeeded"}`))
	}))
	t.Cleanup(srv.Close)
	ref, err := payment.NewStripe("sk_test", srv.URL).Charge(context.Background(), "cus_1", "pm_1", 5000, 9, "invoice-9-5000-k")
	assert.Empty(t, ref)
	assert.ErrorIs(t, err, model.ErrPaymentFailed)
}

func TestStripe_GetIntent(t *testing.T) {
	gw, req := stripeStub(t, 200, `{"id":"pi_1","status":"succeeded","amount":5000,"customer":"cus_1","payment_method":"pm_1",
		"metadata":{"invoice_id":"9"},"latest_charge":{"amount_refunded":0}}`)
	got, err := gw.GetIntent(context.Background(), "pi_1")
	require.NoError(t, err)
	assert.Equal(t, "/v1/payment_intents/pi_1", req.URL.Path)
	assert.Equal(t, "latest_charge", req.URL.Query().Get("expand[]"))
	assert.Equal(t, model.PaymentIntent{ID: "pi_1", Status: "succeeded", AmountCents: 5000, GatewayCustomer: "cus_1", CardID: "pm_1", InvoiceID: 9}, got)

	t.Run("a refund and a missing invoice id are reported", func(t *testing.T) {
		gw, _ := stripeStub(t, 200, `{"id":"pi_2","status":"succeeded","amount":100,"latest_charge":{"amount_refunded":100}}`)
		got, err := gw.GetIntent(context.Background(), "pi_2")
		require.NoError(t, err)
		assert.EqualValues(t, 100, got.RefundedCents)
		assert.Zero(t, got.InvoiceID)
	})
}

func TestStripe_Refund(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{"succeeded", `{"status":"succeeded"}`, false},
		{"pending is on its way", `{"status":"pending"}`, false},
		{"failed is an error", `{"status":"failed"}`, true},
		{"needs action is an error", `{"status":"requires_action"}`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gw, req := stripeStub(t, 200, tt.body)
			err := gw.Refund(context.Background(), "pi_1", "invoice-9-k")
			assert.Equal(t, tt.wantErr, err != nil)
			assert.Equal(t, "/v1/refunds", req.URL.Path)
			assert.Equal(t, "pi_1", req.PostForm.Get("payment_intent"))
			assert.Equal(t, "refund-invoice-9-k", req.Header.Get("Idempotency-Key"))
		})
	}
}

func TestStripe_ProviderErrorIsNotAPaymentFailure(t *testing.T) {
	gw, _ := stripeStub(t, 500, `boom`)
	_, err := gw.CreateSetupIntent(context.Background(), "cus_1")
	require.Error(t, err)
	assert.NotErrorIs(t, err, model.ErrPaymentFailed)
	assert.ErrorContains(t, err, "500")
}

func TestStripe_Unreachable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	assert.Error(t, payment.NewStripe("k", url).DetachCard(context.Background(), "pm_1"))
}
