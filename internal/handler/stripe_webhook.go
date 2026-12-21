package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"clientportal/internal/model"
	"clientportal/internal/service"
)

// SignatureVerifier checks a Stripe-Signature header against the raw request body.
type SignatureVerifier func(header string, body []byte) error

type stripeWebhookHandler struct {
	svc    *service.PaymentMethodService
	verify SignatureVerifier
}

// receive serves POST /webhooks/stripe. The signature is its only protection, so it is checked before the body is read
// as anything else. Three events do something, each for one of our invoices: payment_intent.succeeded books a payment
// the customer confirmed with their bank, payment_intent.payment_failed keeps a failed attempt, and charge.refunded
// reopens the balance of a refunded payment. Every other event is acknowledged and ignored. A failure Stripe should
// retry is a 5xx.
func (h stripeWebhookHandler) receive(c *gin.Context) {
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, maxBodyBytes))
	if err != nil {
		RespondError(c, fmt.Errorf("%w: unreadable body", model.ErrValidation))
		return
	}
	if err := h.verify(c.GetHeader("Stripe-Signature"), body); err != nil {
		RespondError(c, fmt.Errorf("%w: bad signature", model.ErrValidation))
		return
	}
	var ev struct {
		Type string `json:"type"`
		Data struct {
			Object struct {
				ID            string            `json:"id"`
				Customer      string            `json:"customer"`
				Amount        int64             `json:"amount"`
				AmountRefund  int64             `json:"amount_refunded"`
				PaymentIntent string            `json:"payment_intent"` // on a charge
				PaymentMethod string            `json:"payment_method"`
				Metadata      map[string]string `json:"metadata"`
				LastError     struct {
					Code string `json:"code"`
				} `json:"last_payment_error"`
			} `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &ev); err != nil {
		RespondError(c, fmt.Errorf("%w: malformed event", model.ErrValidation))
		return
	}
	obj := ev.Data.Object
	invoiceID, _ := strconv.ParseInt(obj.Metadata["invoice_id"], 10, 64)
	ctx := c.Request.Context()
	switch {
	case ev.Type == "payment_intent.succeeded" && invoiceID > 0 && obj.ID != "" && obj.Customer != "":
		err = h.svc.ConfirmFromEvent(ctx, obj.Customer, invoiceID, obj.ID)
	case ev.Type == "payment_intent.payment_failed" && invoiceID > 0 && obj.ID != "" && obj.Customer != "" && obj.Amount > 0 &&
		obj.LastError.Code != "authentication_required": // that one can still succeed once the cardholder confirms
		err = h.svc.FailedFromEvent(ctx, obj.Customer, invoiceID, obj.ID, obj.PaymentMethod, obj.Amount)
	case ev.Type == "charge.refunded" && obj.PaymentIntent != "":
		err = h.svc.RefundedFromEvent(ctx, obj.PaymentIntent, obj.AmountRefund)
	}
	switch {
	case err == nil:
	case errors.Is(err, model.ErrNotFound), errors.Is(err, model.ErrConflict), errors.Is(err, model.ErrPaymentFailed):
		// Not ours, or no longer bookable (a charge that did not fit was refunded, a partial refund is staff's): a retry
		// would end the same way.
		slog.WarnContext(ctx, "stripe webhook not applied", "event", ev.Type, "object", obj.ID, "invoice", invoiceID, "err", err)
	default:
		RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{})
}
