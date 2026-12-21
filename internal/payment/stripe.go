// Package payment talks to the card processor.
package payment

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"clientportal/internal/model"
)

// Stripe is a service.PaymentGateway over Stripe's REST API (https://docs.stripe.com/api), without the SDK.
type Stripe struct {
	apiKey, baseURL string
	currency        string // lower-case ISO code of a two-decimal currency
	client          *http.Client
}

// NewStripe returns a Stripe gateway. baseURL is the API root, e.g. https://api.stripe.com.
func NewStripe(apiKey, baseURL string) *Stripe {
	return &Stripe{apiKey: apiKey, baseURL: baseURL, currency: "usd", client: &http.Client{Timeout: 10 * time.Second}}
}

// WithCurrency sets the currency charges are made in; an empty code keeps US dollars. Amounts are whole cents, so the
// code must be a two-decimal currency (config checks that).
func (s *Stripe) WithCurrency(code string) *Stripe {
	if code != "" {
		s.currency = code
	}
	return s
}

// do sends one request and decodes the JSON answer into out. idemKey, when set, makes a retry replay the first answer
// (Stripe keeps keys for 24 hours). A 402 is a card problem, reported as model.ErrPaymentFailed.
func (s *Stripe) do(ctx context.Context, method, path string, form url.Values, idemKey string, out any) error {
	target := s.baseURL + path
	var body io.Reader
	if method == http.MethodGet {
		target += "?" + form.Encode()
	} else {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return fmt.Errorf("build stripe request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+s.apiKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("stripe %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusPaymentRequired {
		var e struct {
			Error struct {
				Code          string `json:"code"`
				Message       string `json:"message"`
				PaymentIntent struct {
					ID           string `json:"id"`
					ClientSecret string `json:"client_secret"`
				} `json:"payment_intent"`
			} `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&e)
		// An off-session charge that needs the cardholder fails with this code and hands back the intent to confirm.
		if e.Error.Code == "authentication_required" && e.Error.PaymentIntent.ID != "" {
			return &model.ActionRequired{IntentID: e.Error.PaymentIntent.ID, ClientSecret: e.Error.PaymentIntent.ClientSecret}
		}
		return fmt.Errorf("%w: %s", model.ErrPaymentFailed, e.Error.Message)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("stripe %s: answered %d: %s", path, resp.StatusCode, msg)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("stripe %s: decode answer: %w", path, err)
	}
	return nil
}

// CreateCustomer is idempotent per customerID for 24 hours; the service only calls it while no customer is linked.
func (s *Stripe) CreateCustomer(ctx context.Context, customerID int64) (string, error) {
	id := strconv.FormatInt(customerID, 10)
	var out struct {
		ID string `json:"id"`
	}
	err := s.do(ctx, http.MethodPost, "/v1/customers", url.Values{"metadata[customer_id]": {id}}, "customer-"+id, &out)
	return out.ID, err
}

// CreateSetupIntent returns the client secret Stripe.js confirms the new card with.
func (s *Stripe) CreateSetupIntent(ctx context.Context, gatewayCustomerID string) (string, error) {
	var out struct {
		ClientSecret string `json:"client_secret"`
	}
	err := s.do(ctx, http.MethodPost, "/v1/setup_intents",
		url.Values{"customer": {gatewayCustomerID}, "payment_method_types[]": {"card"}}, "", &out)
	return out.ClientSecret, err
}

// maxCardPages bounds ListCards, so a bad answer cannot loop it forever. shortcut: 10 pages of 100, so cards past the
// thousandth are not seen; raise it if a customer ever has that many.
const maxCardPages = 10

// ListCards returns all of the customer's cards, a page of 100 at a time.
func (s *Stripe) ListCards(ctx context.Context, gatewayCustomerID string) ([]model.Card, error) {
	cards := []model.Card{}
	after := ""
	for range maxCardPages {
		var out struct {
			Data []struct {
				ID   string `json:"id"`
				Card struct {
					Brand    string `json:"brand"`
					Last4    string `json:"last4"`
					ExpMonth int    `json:"exp_month"`
					ExpYear  int    `json:"exp_year"`
				} `json:"card"`
			} `json:"data"`
			HasMore bool `json:"has_more"`
		}
		form := url.Values{"customer": {gatewayCustomerID}, "type": {"card"}, "limit": {"100"}}
		if after != "" {
			form.Set("starting_after", after)
		}
		if err := s.do(ctx, http.MethodGet, "/v1/payment_methods", form, "", &out); err != nil {
			return nil, err
		}
		for _, d := range out.Data {
			cards = append(cards, model.Card{ID: d.ID, Brand: d.Card.Brand, Last4: d.Card.Last4, ExpMonth: d.Card.ExpMonth, ExpYear: d.Card.ExpYear})
		}
		if !out.HasMore || len(out.Data) == 0 {
			break
		}
		after = out.Data[len(out.Data)-1].ID
	}
	return cards, nil
}

// DetachCard removes the card from its customer.
func (s *Stripe) DetachCard(ctx context.Context, cardID string) error {
	return s.do(ctx, http.MethodPost, "/v1/payment_methods/"+url.PathEscape(cardID)+"/detach", url.Values{}, "", &struct{}{})
}

// Charge confirms a payment intent off session and returns its id, in the configured currency (US dollars by default).
// A card that needs bank confirmation is a *model.ActionRequired. invoiceID is
// kept on the intent, so the confirm step can tell which invoice it paid.
func (s *Stripe) Charge(ctx context.Context, gatewayCustomerID, cardID string, amountCents, invoiceID int64, key string) (string, error) {
	var out struct {
		ID           string `json:"id"`
		Status       string `json:"status"`
		ClientSecret string `json:"client_secret"`
	}
	err := s.do(ctx, http.MethodPost, "/v1/payment_intents", url.Values{
		"amount":               {strconv.FormatInt(amountCents, 10)},
		"currency":             {s.currency},
		"customer":             {gatewayCustomerID},
		"payment_method":       {cardID},
		"confirm":              {"true"},
		"off_session":          {"true"},
		"metadata[invoice_id]": {strconv.FormatInt(invoiceID, 10)},
	}, key, &out)
	if err != nil {
		return "", err
	}
	if out.Status == "requires_action" {
		return "", &model.ActionRequired{IntentID: out.ID, ClientSecret: out.ClientSecret}
	}
	if out.Status != "succeeded" {
		return "", fmt.Errorf("%w: payment is %s", model.ErrPaymentFailed, out.Status)
	}
	// A retry under the same key replays the first answer even if that charge was refunded since, so read the
	// intent fresh. shortcut: one extra call per charge, fine at this volume.
	var fresh struct {
		LatestCharge *struct {
			AmountRefunded int64 `json:"amount_refunded"`
		} `json:"latest_charge"`
	}
	if err := s.do(ctx, http.MethodGet, "/v1/payment_intents/"+url.PathEscape(out.ID), url.Values{"expand[]": {"latest_charge"}}, "", &fresh); err != nil {
		return "", err
	}
	if fresh.LatestCharge != nil && fresh.LatestCharge.AmountRefunded > 0 {
		return "", fmt.Errorf("%w: this charge was already refunded, pay again with a new key", model.ErrPaymentFailed)
	}
	return out.ID, nil
}

// GetIntent reads a payment intent, to check what the browser confirmed.
func (s *Stripe) GetIntent(ctx context.Context, id string) (model.PaymentIntent, error) {
	var out struct {
		ID            string            `json:"id"`
		Status        string            `json:"status"`
		Amount        int64             `json:"amount"`
		Customer      string            `json:"customer"`
		PaymentMethod string            `json:"payment_method"`
		Metadata      map[string]string `json:"metadata"`
		LatestCharge  *struct {
			AmountRefunded int64 `json:"amount_refunded"`
		} `json:"latest_charge"`
	}
	if err := s.do(ctx, http.MethodGet, "/v1/payment_intents/"+url.PathEscape(id), url.Values{"expand[]": {"latest_charge"}}, "", &out); err != nil {
		return model.PaymentIntent{}, err
	}
	invoiceID, _ := strconv.ParseInt(out.Metadata["invoice_id"], 10, 64) // absent or malformed is 0: no invoice
	in := model.PaymentIntent{ID: out.ID, Status: out.Status, AmountCents: out.Amount, GatewayCustomer: out.Customer,
		CardID: out.PaymentMethod, InvoiceID: invoiceID}
	if out.LatestCharge != nil {
		in.RefundedCents = out.LatestCharge.AmountRefunded
	}
	return in, nil
}

// Refund gives back the whole payment intent ref. A refund that failed is an error; one still pending is on its way.
func (s *Stripe) Refund(ctx context.Context, ref, key string) error {
	var out struct {
		Status string `json:"status"`
	}
	if err := s.do(ctx, http.MethodPost, "/v1/refunds", url.Values{"payment_intent": {ref}}, "refund-"+key, &out); err != nil {
		return err
	}
	if out.Status != "succeeded" && out.Status != "pending" {
		return fmt.Errorf("stripe refund of %s is %s", ref, out.Status)
	}
	return nil
}
