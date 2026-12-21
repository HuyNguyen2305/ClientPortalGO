package service_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"clientportal/internal/model"
	"clientportal/internal/service"
	"clientportal/tests/unit/mocks"
)

func TestPaymentMethodService_SetupIntent(t *testing.T) {
	t.Run("first use creates and links the gateway customer", func(t *testing.T) {
		links, gw := mocks.NewMockGatewayLinkRepository(t), mocks.NewMockPaymentGateway(t)
		links.EXPECT().StripeID(mock.Anything, int64(3)).Return("", nil)
		gw.EXPECT().CreateCustomer(mock.Anything, int64(3)).Return("cus_1", nil)
		links.EXPECT().SetStripeID(mock.Anything, int64(3), "cus_1").Return(nil)
		gw.EXPECT().CreateSetupIntent(mock.Anything, "cus_1").Return("secret", nil)
		got, err := service.NewPaymentMethodService(links, gw, nil).SetupIntent(context.Background(), 3)
		require.NoError(t, err)
		assert.Equal(t, "secret", got)
	})

	t.Run("a linked customer is reused", func(t *testing.T) {
		links, gw := mocks.NewMockGatewayLinkRepository(t), mocks.NewMockPaymentGateway(t)
		links.EXPECT().StripeID(mock.Anything, int64(3)).Return("cus_1", nil)
		gw.EXPECT().CreateSetupIntent(mock.Anything, "cus_1").Return("secret", nil)
		_, err := service.NewPaymentMethodService(links, gw, nil).SetupIntent(context.Background(), 3)
		require.NoError(t, err)
	})

	t.Run("gateway failure is returned and nothing is linked", func(t *testing.T) {
		links, gw := mocks.NewMockGatewayLinkRepository(t), mocks.NewMockPaymentGateway(t)
		boom := errors.New("stripe down")
		links.EXPECT().StripeID(mock.Anything, int64(3)).Return("", nil)
		gw.EXPECT().CreateCustomer(mock.Anything, int64(3)).Return("", boom)
		_, err := service.NewPaymentMethodService(links, gw, nil).SetupIntent(context.Background(), 3)
		assert.ErrorIs(t, err, boom)
	})
}

func TestPaymentMethodService_List(t *testing.T) {
	t.Run("no gateway customer means no cards and no gateway call", func(t *testing.T) {
		links, gw := mocks.NewMockGatewayLinkRepository(t), mocks.NewMockPaymentGateway(t)
		links.EXPECT().StripeID(mock.Anything, int64(3)).Return("", nil)
		got, err := service.NewPaymentMethodService(links, gw, nil).List(context.Background(), 3)
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("returns the gateway cards", func(t *testing.T) {
		links, gw := mocks.NewMockGatewayLinkRepository(t), mocks.NewMockPaymentGateway(t)
		cards := []model.Card{{ID: "pm_1", Last4: "4242"}}
		links.EXPECT().StripeID(mock.Anything, int64(3)).Return("cus_1", nil)
		gw.EXPECT().ListCards(mock.Anything, "cus_1").Return(cards, nil)
		got, err := service.NewPaymentMethodService(links, gw, nil).List(context.Background(), 3)
		require.NoError(t, err)
		assert.Equal(t, cards, got)
	})
}

func TestPaymentMethodService_Delete(t *testing.T) {
	tests := []struct {
		name     string
		stripeID string
		cardID   string
		detach   bool
		wantErr  error
	}{
		{"own card is detached", "cus_1", "pm_1", true, nil},
		{"someone else's card is not found", "cus_1", "pm_other", false, model.ErrNotFound},
		{"no gateway customer is not found", "", "pm_1", false, model.ErrNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			links, gw := mocks.NewMockGatewayLinkRepository(t), mocks.NewMockPaymentGateway(t)
			links.EXPECT().StripeID(mock.Anything, int64(3)).Return(tt.stripeID, nil)
			if tt.stripeID != "" {
				gw.EXPECT().ListCards(mock.Anything, tt.stripeID).Return([]model.Card{{ID: "pm_1", Brand: "visa", Last4: "4242"}}, nil)
			}
			if tt.detach {
				gw.EXPECT().DetachCard(mock.Anything, tt.cardID).Return(nil)
			}
			err := service.NewPaymentMethodService(links, gw, nil).Delete(context.Background(), 3, tt.cardID)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestPaymentMethodService_PayInvoice(t *testing.T) {
	declined := fmt.Errorf("%w: card declined", model.ErrPaymentFailed)
	invoice := func(status model.Status) model.BillingDocument {
		return model.BillingDocument{ID: 9, Status: status, TotalCents: 6500, AmountPaidCents: 1500}
	}
	errTimeout := errors.New("stripe: client timeout")
	tests := []struct {
		name      string
		status    model.Status
		cards     []model.Card
		chargeErr error
		bookErr   error
		wantErr   error
		charges   bool
		books     bool
	}{
		{"open invoice is charged its balance due and booked", model.StatusOpen, []model.Card{{ID: "pm_1", Brand: "visa", Last4: "4242"}}, nil, nil, nil, true, true},
		{"partially paid invoice can be paid", model.StatusPartiallyPaid, []model.Card{{ID: "pm_1", Brand: "visa", Last4: "4242"}}, nil, nil, nil, true, true},
		{"draft is a conflict and never charged", model.StatusDraft, nil, nil, nil, model.ErrConflict, false, false},
		{"paid is a conflict and never charged", model.StatusPaid, nil, nil, nil, model.ErrConflict, false, false},
		{"void is a conflict and never charged", model.StatusVoid, nil, nil, nil, model.ErrConflict, false, false},
		{"someone else's card is not found and never charged", model.StatusOpen, []model.Card{{ID: "pm_other"}}, nil, nil, model.ErrNotFound, false, false},
		{"a card that needs the bank is returned with its intent, and nothing is booked", model.StatusOpen, []model.Card{{ID: "pm_1", Brand: "visa", Last4: "4242"}},
			&model.ActionRequired{IntentID: "pi_1", ClientSecret: "secret"}, nil, model.ErrPaymentFailed, true, false},
		{"a decline books nothing", model.StatusOpen, []model.Card{{ID: "pm_1", Brand: "visa", Last4: "4242"}}, declined, nil, model.ErrPaymentFailed, true, false},
		{"an unknown charge failure is returned, books and refunds nothing", model.StatusOpen, []model.Card{{ID: "pm_1", Brand: "visa", Last4: "4242"}}, errTimeout, nil, errTimeout, true, false},
		{"a booking failure after the charge is returned", model.StatusOpen, []model.Card{{ID: "pm_1", Brand: "visa", Last4: "4242"}}, nil, model.ErrConflict, model.ErrConflict, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			links, gw, inv := mocks.NewMockGatewayLinkRepository(t), mocks.NewMockPaymentGateway(t), mocks.NewMockInvoiceBooker(t)
			inv.EXPECT().Get(mock.Anything, int64(3), model.ParentInvoice, int64(9)).Return(invoice(tt.status), nil)
			inv.EXPECT().PaymentRecorded(mock.Anything, int64(3), int64(9), "key-1").Return(false, nil)
			if tt.status == model.StatusOpen || tt.status == model.StatusPartiallyPaid {
				links.EXPECT().StripeID(mock.Anything, int64(3)).Return("cus_1", nil)
				gw.EXPECT().ListCards(mock.Anything, "cus_1").Return(tt.cards, nil)
			}
			if tt.charges {
				gw.EXPECT().Charge(mock.Anything, "cus_1", "pm_1", int64(5000), int64(9), "invoice-9-5000-key-1").Return("pi_1", tt.chargeErr)
			}
			if tt.books {
				inv.EXPECT().RecordPayment(mock.Anything, int64(3), int64(9), int64(5000), "key-1", visa4242).
					Return(model.BillingDocument{ID: 9}, tt.bookErr)
			}
			if tt.bookErr != nil { // the customer's money goes back when the payment cannot be booked
				gw.EXPECT().Refund(mock.Anything, "pi_1", "invoice-9-5000-key-1").Return(nil)
			}
			_, err := service.NewPaymentMethodService(links, gw, inv).PayInvoice(context.Background(), 3, 9, "pm_1", "key-1")
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestPaymentMethodService_PayInvoice_RefundFailureIsReportedWithItsKey(t *testing.T) {
	links, gw, inv := mocks.NewMockGatewayLinkRepository(t), mocks.NewMockPaymentGateway(t), mocks.NewMockInvoiceBooker(t)
	open := model.BillingDocument{ID: 9, Status: model.StatusOpen, TotalCents: 5000}
	inv.EXPECT().Get(mock.Anything, int64(3), model.ParentInvoice, int64(9)).Return(open, nil)
	inv.EXPECT().PaymentRecorded(mock.Anything, int64(3), int64(9), "key-1").Return(false, nil)
	links.EXPECT().StripeID(mock.Anything, int64(3)).Return("cus_1", nil)
	gw.EXPECT().ListCards(mock.Anything, "cus_1").Return([]model.Card{{ID: "pm_1", Brand: "visa", Last4: "4242"}}, nil)
	gw.EXPECT().Charge(mock.Anything, "cus_1", "pm_1", int64(5000), int64(9), "invoice-9-5000-key-1").Return("pi_1", nil)
	inv.EXPECT().RecordPayment(mock.Anything, int64(3), int64(9), int64(5000), "key-1", visa4242).
		Return(model.BillingDocument{}, model.ErrConflict)
	refundErr := errors.New("gateway down")
	gw.EXPECT().Refund(mock.Anything, "pi_1", "invoice-9-5000-key-1").Return(refundErr)

	_, err := service.NewPaymentMethodService(links, gw, inv).PayInvoice(context.Background(), 3, 9, "pm_1", "key-1")
	assert.ErrorIs(t, err, model.ErrConflict)
	assert.ErrorIs(t, err, refundErr)
	assert.ErrorContains(t, err, "invoice-9-5000-key-1")
}

func TestPaymentMethodService_PayInvoice_SameKeyOnTwoInvoicesChargesWithDifferentGatewayKeys(t *testing.T) {
	links, gw, inv := mocks.NewMockGatewayLinkRepository(t), mocks.NewMockPaymentGateway(t), mocks.NewMockInvoiceBooker(t)
	links.EXPECT().StripeID(mock.Anything, int64(3)).Return("cus_1", nil)
	gw.EXPECT().ListCards(mock.Anything, "cus_1").Return([]model.Card{{ID: "pm_1", Brand: "visa", Last4: "4242"}}, nil)
	for _, id := range []int64{9, 10} {
		open := model.BillingDocument{ID: id, Status: model.StatusOpen, TotalCents: 5000}
		inv.EXPECT().Get(mock.Anything, int64(3), model.ParentInvoice, id).Return(open, nil)
		inv.EXPECT().PaymentRecorded(mock.Anything, int64(3), id, "key-1").Return(false, nil)
		gw.EXPECT().Charge(mock.Anything, "cus_1", "pm_1", int64(5000), id, fmt.Sprintf("invoice-%d-5000-key-1", id)).Return("pi_1", nil)
		inv.EXPECT().RecordPayment(mock.Anything, int64(3), id, int64(5000), "key-1", visa4242).Return(open, nil)
	}
	svc := service.NewPaymentMethodService(links, gw, inv)
	for _, id := range []int64{9, 10} {
		_, err := svc.PayInvoice(context.Background(), 3, id, "pm_1", "key-1")
		require.NoError(t, err)
	}
}

func TestPaymentMethodService_PayInvoice_RetryDoesNotChargeAgain(t *testing.T) {
	links, gw, inv := mocks.NewMockGatewayLinkRepository(t), mocks.NewMockPaymentGateway(t), mocks.NewMockInvoiceBooker(t)
	paid := model.BillingDocument{ID: 9, Status: model.StatusPaid, TotalCents: 6500, AmountPaidCents: 6500}
	inv.EXPECT().Get(mock.Anything, int64(3), model.ParentInvoice, int64(9)).Return(paid, nil)
	inv.EXPECT().PaymentRecorded(mock.Anything, int64(3), int64(9), "key-1").Return(true, nil)
	got, err := service.NewPaymentMethodService(links, gw, inv).PayInvoice(context.Background(), 3, 9, "pm_1", "key-1")
	require.NoError(t, err)
	assert.Equal(t, paid, got)
}

// visa4242 is how a payment with the test cards above is booked: as a card payment with the card's summary.
var visa4242 = model.PaymentSource{Method: model.MethodCard, CardBrand: "visa", CardLast4: "4242", GatewayRef: "pi_1"}

func TestPaymentMethodService_ConfirmPayment(t *testing.T) {
	visa := []model.Card{{ID: "pm_1", Brand: "visa", Last4: "4242"}}
	intent := func(mutate func(*model.PaymentIntent)) model.PaymentIntent {
		in := model.PaymentIntent{ID: "pi_1", Status: "succeeded", AmountCents: 5000, GatewayCustomer: "cus_1", CardID: "pm_1", InvoiceID: 9}
		if mutate != nil {
			mutate(&in)
		}
		return in
	}
	open := model.BillingDocument{ID: 9, Status: model.StatusOpen, TotalCents: 5000}
	tests := []struct {
		name    string
		intent  model.PaymentIntent
		invoice model.BillingDocument
		wantErr error
		books   bool
		refunds bool
	}{
		{"a succeeded intent for this invoice is booked", intent(nil), open, nil, true, false},
		{"another customer's gateway customer is not found", intent(func(i *model.PaymentIntent) { i.GatewayCustomer = "cus_other" }), open, model.ErrNotFound, false, false},
		{"an intent made for another invoice is not found", intent(func(i *model.PaymentIntent) { i.InvoiceID = 10 }), open, model.ErrNotFound, false, false},
		{"an intent the cardholder has not confirmed is a failed payment", intent(func(i *model.PaymentIntent) { i.Status = "requires_action" }), open, model.ErrPaymentFailed, false, false},
		{"an intent already refunded is a failed payment", intent(func(i *model.PaymentIntent) { i.RefundedCents = 5000 }), open, model.ErrPaymentFailed, false, false},
		{"a balance that changed since the charge is refunded", intent(nil),
			model.BillingDocument{ID: 9, Status: model.StatusPartiallyPaid, TotalCents: 5000, AmountPaidCents: 1000}, model.ErrConflict, false, true},
		{"an invoice paid since the charge is refunded", intent(nil),
			model.BillingDocument{ID: 9, Status: model.StatusPaid, TotalCents: 5000, AmountPaidCents: 5000}, model.ErrConflict, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			links, gw, inv := mocks.NewMockGatewayLinkRepository(t), mocks.NewMockPaymentGateway(t), mocks.NewMockInvoiceBooker(t)
			inv.EXPECT().Get(mock.Anything, int64(3), model.ParentInvoice, int64(9)).Return(tt.invoice, nil)
			inv.EXPECT().PaymentRecorded(mock.Anything, int64(3), int64(9), "confirm-pi_1").Return(false, nil)
			gw.EXPECT().GetIntent(mock.Anything, "pi_1").Return(tt.intent, nil)
			links.EXPECT().StripeID(mock.Anything, int64(3)).Return("cus_1", nil)
			gw.EXPECT().ListCards(mock.Anything, "cus_1").Return(visa, nil).Maybe() // only once the intent is the customer's
			if tt.books {
				inv.EXPECT().RecordPayment(mock.Anything, int64(3), int64(9), int64(5000), "confirm-pi_1", visa4242).Return(tt.invoice, nil)
			}
			if tt.refunds {
				gw.EXPECT().Refund(mock.Anything, "pi_1", "invoice-9-5000-confirm-pi_1").Return(nil)
			}
			_, err := service.NewPaymentMethodService(links, gw, inv).ConfirmPayment(context.Background(), 3, 9, "pi_1")
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}

	t.Run("a booking failure refunds the charge", func(t *testing.T) {
		links, gw, inv := mocks.NewMockGatewayLinkRepository(t), mocks.NewMockPaymentGateway(t), mocks.NewMockInvoiceBooker(t)
		inv.EXPECT().Get(mock.Anything, int64(3), model.ParentInvoice, int64(9)).Return(open, nil)
		inv.EXPECT().PaymentRecorded(mock.Anything, int64(3), int64(9), "confirm-pi_1").Return(false, nil)
		gw.EXPECT().GetIntent(mock.Anything, "pi_1").Return(intent(nil), nil)
		links.EXPECT().StripeID(mock.Anything, int64(3)).Return("cus_1", nil)
		gw.EXPECT().ListCards(mock.Anything, "cus_1").Return(visa, nil)
		inv.EXPECT().RecordPayment(mock.Anything, int64(3), int64(9), int64(5000), "confirm-pi_1", visa4242).Return(model.BillingDocument{}, model.ErrConflict)
		gw.EXPECT().Refund(mock.Anything, "pi_1", "invoice-9-5000-confirm-pi_1").Return(nil)
		_, err := service.NewPaymentMethodService(links, gw, inv).ConfirmPayment(context.Background(), 3, 9, "pi_1")
		assert.ErrorIs(t, err, model.ErrConflict)
	})

	t.Run("a card removed since the charge is still booked", func(t *testing.T) {
		links, gw, inv := mocks.NewMockGatewayLinkRepository(t), mocks.NewMockPaymentGateway(t), mocks.NewMockInvoiceBooker(t)
		inv.EXPECT().Get(mock.Anything, int64(3), model.ParentInvoice, int64(9)).Return(open, nil)
		inv.EXPECT().PaymentRecorded(mock.Anything, int64(3), int64(9), "confirm-pi_1").Return(false, nil)
		gw.EXPECT().GetIntent(mock.Anything, "pi_1").Return(intent(nil), nil)
		links.EXPECT().StripeID(mock.Anything, int64(3)).Return("cus_1", nil)
		gw.EXPECT().ListCards(mock.Anything, "cus_1").Return(nil, nil)
		inv.EXPECT().RecordPayment(mock.Anything, int64(3), int64(9), int64(5000), "confirm-pi_1", model.PaymentSource{Method: model.MethodCard, GatewayRef: "pi_1"}).
			Return(open, nil)
		_, err := service.NewPaymentMethodService(links, gw, inv).ConfirmPayment(context.Background(), 3, 9, "pi_1")
		require.NoError(t, err)
	})

	t.Run("a retry that was already booked changes nothing", func(t *testing.T) {
		links, gw, inv := mocks.NewMockGatewayLinkRepository(t), mocks.NewMockPaymentGateway(t), mocks.NewMockInvoiceBooker(t)
		paid := model.BillingDocument{ID: 9, Status: model.StatusPaid, TotalCents: 5000, AmountPaidCents: 5000}
		inv.EXPECT().Get(mock.Anything, int64(3), model.ParentInvoice, int64(9)).Return(paid, nil)
		inv.EXPECT().PaymentRecorded(mock.Anything, int64(3), int64(9), "confirm-pi_1").Return(true, nil)
		got, err := service.NewPaymentMethodService(links, gw, inv).ConfirmPayment(context.Background(), 3, 9, "pi_1")
		require.NoError(t, err)
		assert.Equal(t, paid, got)
	})
}

func TestPaymentMethodService_ConfirmFromEvent(t *testing.T) {
	t.Run("books for the customer the Stripe customer belongs to", func(t *testing.T) {
		links, gw, inv := mocks.NewMockGatewayLinkRepository(t), mocks.NewMockPaymentGateway(t), mocks.NewMockInvoiceBooker(t)
		links.EXPECT().CustomerIDByStripeID(mock.Anything, "cus_1").Return(int64(3), nil)
		// ConfirmPayment's own steps, which have their tests: here only that it ran for customer 3
		paid := model.BillingDocument{ID: 9, Status: model.StatusPaid}
		inv.EXPECT().Get(mock.Anything, int64(3), model.ParentInvoice, int64(9)).Return(paid, nil)
		inv.EXPECT().PaymentRecorded(mock.Anything, int64(3), int64(9), "confirm-pi_1").Return(true, nil)
		require.NoError(t, service.NewPaymentMethodService(links, gw, inv).ConfirmFromEvent(context.Background(), "cus_1", 9, "pi_1"))
	})

	t.Run("a Stripe customer nobody is linked to is not found, and nothing else runs", func(t *testing.T) {
		links, gw, inv := mocks.NewMockGatewayLinkRepository(t), mocks.NewMockPaymentGateway(t), mocks.NewMockInvoiceBooker(t)
		links.EXPECT().CustomerIDByStripeID(mock.Anything, "cus_x").Return(int64(0), model.ErrNotFound)
		err := service.NewPaymentMethodService(links, gw, inv).ConfirmFromEvent(context.Background(), "cus_x", 9, "pi_1")
		assert.ErrorIs(t, err, model.ErrNotFound)
	})
}

func TestPaymentMethodService_FailedFromEvent(t *testing.T) {
	t.Run("keeps the attempt with the card's summary", func(t *testing.T) {
		links, gw, inv := mocks.NewMockGatewayLinkRepository(t), mocks.NewMockPaymentGateway(t), mocks.NewMockInvoiceBooker(t)
		links.EXPECT().CustomerIDByStripeID(mock.Anything, "cus_1").Return(int64(3), nil)
		gw.EXPECT().ListCards(mock.Anything, "cus_1").Return([]model.Card{{ID: "pm_1", Brand: "visa", Last4: "4242"}}, nil)
		inv.EXPECT().RecordFailedPayment(mock.Anything, int64(3), int64(9), int64(5000), visa4242).Return(nil)
		require.NoError(t, service.NewPaymentMethodService(links, gw, inv).FailedFromEvent(context.Background(), "cus_1", 9, "pi_1", "pm_1", 5000))
	})

	t.Run("a card that is gone is kept without its summary", func(t *testing.T) {
		links, gw, inv := mocks.NewMockGatewayLinkRepository(t), mocks.NewMockPaymentGateway(t), mocks.NewMockInvoiceBooker(t)
		links.EXPECT().CustomerIDByStripeID(mock.Anything, "cus_1").Return(int64(3), nil)
		gw.EXPECT().ListCards(mock.Anything, "cus_1").Return(nil, errors.New("stripe down"))
		inv.EXPECT().RecordFailedPayment(mock.Anything, int64(3), int64(9), int64(5000),
			model.PaymentSource{Method: model.MethodCard, GatewayRef: "pi_1"}).Return(nil)
		require.NoError(t, service.NewPaymentMethodService(links, gw, inv).FailedFromEvent(context.Background(), "cus_1", 9, "pi_1", "pm_1", 5000))
	})

	t.Run("a Stripe customer nobody is linked to is not found", func(t *testing.T) {
		links, gw, inv := mocks.NewMockGatewayLinkRepository(t), mocks.NewMockPaymentGateway(t), mocks.NewMockInvoiceBooker(t)
		links.EXPECT().CustomerIDByStripeID(mock.Anything, "cus_x").Return(int64(0), model.ErrNotFound)
		err := service.NewPaymentMethodService(links, gw, inv).FailedFromEvent(context.Background(), "cus_x", 9, "pi_1", "pm_1", 5000)
		assert.ErrorIs(t, err, model.ErrNotFound)
	})
}

func TestPaymentMethodService_RefundedFromEvent(t *testing.T) {
	links, gw, inv := mocks.NewMockGatewayLinkRepository(t), mocks.NewMockPaymentGateway(t), mocks.NewMockInvoiceBooker(t)
	inv.EXPECT().RefundPayment(mock.Anything, "pi_1", int64(5000)).Return(nil)
	require.NoError(t, service.NewPaymentMethodService(links, gw, inv).RefundedFromEvent(context.Background(), "pi_1", 5000))
}
