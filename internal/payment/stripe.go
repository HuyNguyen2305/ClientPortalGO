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
	client          *http.Client
}

// NewStripe returns a Stripe gateway. baseURL is the API root, e.g. https://api.stripe.com.
func NewStripe(apiKey, baseURL string) *Stripe {
	return &Stripe{apiKey: apiKey, baseURL: baseURL, client: &http.Client{Timeout: 10 * time.Second}}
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
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&e)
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

// ListCards returns the customer's cards. shortcut: first 100 only, page with starting_after when a customer needs more.
func (s *Stripe) ListCards(ctx context.Context, gatewayCustomerID string) ([]model.Card, error) {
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
	}
	if err := s.do(ctx, http.MethodGet, "/v1/payment_methods", url.Values{"customer": {gatewayCustomerID}, "type": {"card"}, "limit": {"100"}}, "", &out); err != nil {
		return nil, err
	}
	cards := make([]model.Card, 0, len(out.Data))
	for _, d := range out.Data {
		cards = append(cards, model.Card{ID: d.ID, Brand: d.Card.Brand, Last4: d.Card.Last4, ExpMonth: d.Card.ExpMonth, ExpYear: d.Card.ExpYear})
	}
	return cards, nil
}

// DetachCard removes the card from its customer.
func (s *Stripe) DetachCard(ctx context.Context, cardID string) error {
	return s.do(ctx, http.MethodPost, "/v1/payment_methods/"+url.PathEscape(cardID)+"/detach", url.Values{}, "", &struct{}{})
}

// Charge confirms a payment intent off session and returns its id. shortcut: US dollars only, change when the
// business bills in another currency. A card that needs bank confirmation leaves the intent unsucceeded, so it fails.
func (s *Stripe) Charge(ctx context.Context, gatewayCustomerID, cardID string, amountCents int64, key string) (string, error) {
	var out struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	err := s.do(ctx, http.MethodPost, "/v1/payment_intents", url.Values{
		"amount":         {strconv.FormatInt(amountCents, 10)},
		"currency":       {"usd"},
		"customer":       {gatewayCustomerID},
		"payment_method": {cardID},
		"confirm":        {"true"},
		"off_session":    {"true"},
	}, key, &out)
	if err != nil {
		return "", err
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
