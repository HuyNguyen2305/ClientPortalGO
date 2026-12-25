package service_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"clientportal/internal/model"
	"clientportal/internal/service"
	"clientportal/tests/unit/mocks"
)

const custID = int64(3)

type docFixture struct {
	docs *mocks.MockBillingDocumentRepository
	locs *mocks.MockLocationRepository
	svc  *service.BillingDocumentService
}

func newDocFixture(t *testing.T) docFixture {
	docs := mocks.NewMockBillingDocumentRepository(t)
	locs := mocks.NewMockLocationRepository(t)
	// The transaction mock runs its callback against the same repository mock.
	docs.EXPECT().WithTx(mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, fn func(service.BillingDocumentRepository) error) error { return fn(docs) }).
		Maybe()
	return docFixture{docs: docs, locs: locs, svc: service.NewBillingDocumentService(docs, locs, fixedNow)}
}

func twoItems() []model.Item {
	return []model.Item{{Name: "Service", Quantity: 2, UnitPriceCents: 6500}, {Name: "Bait", Quantity: 3, UnitPriceCents: 100}}
}

func validInput() model.DocumentInput {
	return model.DocumentInput{
		LocationID:   7,
		Title:        "Bi-Monthly Service",
		DocumentDate: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
		Items:        twoItems(),
	}
}

func TestBillingDocumentService_Create(t *testing.T) {
	t.Run("unknown location", func(t *testing.T) {
		f := newDocFixture(t)
		f.locs.EXPECT().Get(mock.Anything, custID, int64(7)).Return(model.Location{}, fmt.Errorf("get: %w", model.ErrNotFound))
		_, err := f.svc.Create(context.Background(), custID, model.ParentInvoice, validInput())
		assert.True(t, errors.Is(err, model.ErrNotFound), "got %v", err)
	})

	t.Run("blank title", func(t *testing.T) {
		f := newDocFixture(t)
		in := validInput()
		in.Title = "   "
		_, err := f.svc.Create(context.Background(), custID, model.ParentInvoice, in)
		assert.True(t, errors.Is(err, model.ErrValidation), "got %v", err)
	})

	for _, pt := range []model.ParentType{model.ParentInvoice, model.ParentEstimate} {
		t.Run("valid "+string(pt), func(t *testing.T) {
			f := newDocFixture(t)
			f.locs.EXPECT().Get(mock.Anything, custID, int64(7)).Return(model.Location{ID: 7, CustomerID: custID}, nil)
			f.docs.EXPECT().Create(mock.Anything, mock.MatchedBy(func(d model.BillingDocument) bool {
				return d.Status == model.StatusDraft && d.TotalCents == 13300 && d.ParentType == pt &&
					d.CustomerID == custID && d.Location.ID == 7 && d.Title == "Bi-Monthly Service" && len(d.Items) == 2
			})).Return(int64(40), nil)
			f.docs.EXPECT().Get(mock.Anything, custID, pt, int64(40)).Return(model.BillingDocument{ID: 40, ParentType: pt}, nil)
			f.docs.EXPECT().ListItems(mock.Anything, int64(40)).Return(twoItems(), nil)

			got, err := f.svc.Create(context.Background(), custID, pt, validInput())
			require.NoError(t, err)
			assert.Equal(t, int64(40), got.ID)
			assert.Len(t, got.Items, 2)
		})
	}
}

func TestBillingDocumentService_Get(t *testing.T) {
	t.Run("returns the items", func(t *testing.T) {
		f := newDocFixture(t)
		f.docs.EXPECT().Get(mock.Anything, custID, model.ParentInvoice, int64(9)).Return(model.BillingDocument{ID: 9}, nil)
		f.docs.EXPECT().ListItems(mock.Anything, int64(9)).Return(twoItems(), nil)
		got, err := f.svc.Get(context.Background(), custID, model.ParentInvoice, 9)
		require.NoError(t, err)
		assert.Equal(t, twoItems(), got.Items)
	})

	t.Run("document lookup fails", func(t *testing.T) {
		f := newDocFixture(t)
		f.docs.EXPECT().Get(mock.Anything, custID, model.ParentInvoice, int64(9)).Return(model.BillingDocument{}, model.ErrNotFound)
		f.docs.EXPECT().ListItems(mock.Anything, int64(9)).Return(nil, nil).Maybe()
		_, err := f.svc.Get(context.Background(), custID, model.ParentInvoice, 9)
		assert.True(t, errors.Is(err, model.ErrNotFound), "got %v", err)
	})

	t.Run("item lookup fails", func(t *testing.T) {
		f := newDocFixture(t)
		boom := errors.New("boom")
		f.docs.EXPECT().Get(mock.Anything, custID, model.ParentInvoice, int64(9)).Return(model.BillingDocument{ID: 9}, nil).Maybe()
		f.docs.EXPECT().ListItems(mock.Anything, int64(9)).Return(nil, boom)
		_, err := f.svc.Get(context.Background(), custID, model.ParentInvoice, 9)
		assert.True(t, errors.Is(err, boom), "got %v", err)
	})
}

func TestBillingDocumentService_UpdateAndDeleteNeedDraft(t *testing.T) {
	for _, status := range []model.Status{model.StatusOpen, model.StatusDraft} {
		t.Run("update "+string(status), func(t *testing.T) {
			f := newDocFixture(t)
			f.locs.EXPECT().Get(mock.Anything, custID, int64(7)).Return(model.Location{ID: 7}, nil)
			f.docs.EXPECT().GetForUpdate(mock.Anything, custID, model.ParentInvoice, int64(9)).
				Return(model.BillingDocument{ID: 9, Status: status}, nil)
			if status == model.StatusDraft {
				f.docs.EXPECT().Update(mock.Anything, mock.MatchedBy(func(d model.BillingDocument) bool {
					return d.ID == 9 && d.TotalCents == 13300 && d.Location.ID == 7
				})).Return(nil).Once()
				f.docs.EXPECT().Get(mock.Anything, custID, model.ParentInvoice, int64(9)).Return(model.BillingDocument{ID: 9}, nil)
				f.docs.EXPECT().ListItems(mock.Anything, int64(9)).Return(twoItems(), nil)
			}
			_, err := f.svc.Update(context.Background(), custID, model.ParentInvoice, 9, validInput())
			if status == model.StatusOpen {
				assert.True(t, errors.Is(err, model.ErrConflict), "got %v", err)
				return
			}
			require.NoError(t, err)
		})

		t.Run("delete "+string(status), func(t *testing.T) {
			f := newDocFixture(t)
			f.docs.EXPECT().GetForUpdate(mock.Anything, custID, model.ParentEstimate, int64(9)).
				Return(model.BillingDocument{ID: 9, Status: status}, nil)
			if status == model.StatusDraft {
				f.docs.EXPECT().Delete(mock.Anything, int64(9)).Return(nil).Once()
			}
			err := f.svc.Delete(context.Background(), custID, model.ParentEstimate, 9)
			if status == model.StatusOpen {
				assert.True(t, errors.Is(err, model.ErrConflict), "got %v", err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestBillingDocumentService_List(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }
	rows := []model.BillingDocument{{ID: 3, DocumentDate: day(10)}, {ID: 2, DocumentDate: day(9)}, {ID: 1, DocumentDate: day(8)}}

	t.Run("limit below one", func(t *testing.T) {
		f := newDocFixture(t)
		_, _, err := f.svc.List(context.Background(), model.DocumentFilter{CustomerID: custID, ParentType: model.ParentInvoice, Limit: 0})
		assert.True(t, errors.Is(err, model.ErrValidation), "got %v", err)
	})

	t.Run("status of the other type", func(t *testing.T) {
		f := newDocFixture(t)
		s := model.StatusAccepted
		_, _, err := f.svc.List(context.Background(), model.DocumentFilter{CustomerID: custID, ParentType: model.ParentInvoice, Status: &s, Limit: 2})
		assert.True(t, errors.Is(err, model.ErrValidation), "got %v", err)
	})

	t.Run("more rows than the page", func(t *testing.T) {
		f := newDocFixture(t)
		f.docs.EXPECT().List(mock.Anything, mock.MatchedBy(func(fl model.DocumentFilter) bool { return fl.Limit == 3 })).Return(rows, nil)
		got, next, err := f.svc.List(context.Background(), model.DocumentFilter{CustomerID: custID, ParentType: model.ParentInvoice, Limit: 2})
		require.NoError(t, err)
		assert.Len(t, got, 2)
		require.NotNil(t, next)
		assert.Equal(t, model.DocumentCursor{Date: day(9), ID: 2}, *next)
	})

	t.Run("last page", func(t *testing.T) {
		f := newDocFixture(t)
		f.docs.EXPECT().List(mock.Anything, mock.Anything).Return(rows[:2], nil)
		got, next, err := f.svc.List(context.Background(), model.DocumentFilter{CustomerID: custID, ParentType: model.ParentInvoice, Limit: 2})
		require.NoError(t, err)
		assert.Len(t, got, 2)
		assert.Nil(t, next)
	})
}

func TestRecordFailedPayment(t *testing.T) {
	src := model.PaymentSource{CardBrand: "visa", CardLast4: "4242", GatewayRef: "pi_1"}

	t.Run("keeps the attempt as a card payment, without touching the invoice", func(t *testing.T) {
		f := newDocFixture(t)
		f.docs.EXPECT().Get(mock.Anything, custID, model.ParentInvoice, int64(9)).Return(model.BillingDocument{ID: 9, Status: model.StatusOpen}, nil)
		f.docs.EXPECT().AddFailedPayment(mock.Anything, int64(9), int64(5000),
			model.PaymentSource{Method: model.MethodCard, CardBrand: "visa", CardLast4: "4242", GatewayRef: "pi_1"}).Return(nil)
		require.NoError(t, f.svc.RecordFailedPayment(context.Background(), custID, 9, 5000, src))
	})

	t.Run("someone else's invoice is not found and nothing is kept", func(t *testing.T) {
		f := newDocFixture(t)
		f.docs.EXPECT().Get(mock.Anything, custID, model.ParentInvoice, int64(9)).Return(model.BillingDocument{}, model.ErrNotFound)
		assert.ErrorIs(t, f.svc.RecordFailedPayment(context.Background(), custID, 9, 5000, src), model.ErrNotFound)
	})
}

func TestRefundPayment(t *testing.T) {
	link := func(status string) model.PaymentLink {
		return model.PaymentLink{PaymentID: 7, DocumentID: 9, CustomerID: custID, AmountCents: 5000, Status: status}
	}
	tests := []struct {
		name       string
		link       model.PaymentLink
		refunded   int64
		invoice    model.BillingDocument
		wantStatus model.Status // the invoice's new status when it is written
		wantErr    error
	}{
		{"a full refund of the only payment reopens the invoice", link("paid"), 5000,
			model.BillingDocument{ID: 9, Status: model.StatusPaid, TotalCents: 5000, AmountPaidCents: 5000}, model.StatusOpen, nil},
		{"a full refund of one of two payments leaves it partially paid", link("paid"), 5000,
			model.BillingDocument{ID: 9, Status: model.StatusPaid, TotalCents: 8000, AmountPaidCents: 8000}, model.StatusPartiallyPaid, nil},
		{"a partially paid invoice reopens when its only payment goes back", link("paid"), 5000,
			model.BillingDocument{ID: 9, Status: model.StatusPartiallyPaid, TotalCents: 8000, AmountPaidCents: 5000}, model.StatusOpen, nil},
		{"a refund of more than the payment still counts as full", link("paid"), 6000,
			model.BillingDocument{ID: 9, Status: model.StatusPaid, TotalCents: 5000, AmountPaidCents: 5000}, model.StatusOpen, nil},
		{"a partial refund is left to staff", link("paid"), 2000, model.BillingDocument{}, "", model.ErrConflict},
		{"an invoice that cannot take a refund is a conflict", link("paid"), 5000,
			model.BillingDocument{ID: 9, Status: model.StatusVoid, TotalCents: 5000, AmountPaidCents: 5000}, "", model.ErrConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newDocFixture(t)
			f.docs.EXPECT().PaymentByRef(mock.Anything, "pi_1").Return(tt.link, nil)
			if tt.invoice.ID != 0 {
				f.docs.EXPECT().GetForUpdate(mock.Anything, custID, model.ParentInvoice, int64(9)).Return(tt.invoice, nil)
			}
			if tt.wantStatus != "" {
				f.docs.EXPECT().MarkPaymentRefunded(mock.Anything, int64(7), int64(9), int64(5000), tt.wantStatus).Return(nil)
			}
			err := f.svc.RefundPayment(context.Background(), "pi_1", tt.refunded)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}

	t.Run("a payment that is not ours is not found", func(t *testing.T) {
		f := newDocFixture(t)
		f.docs.EXPECT().PaymentByRef(mock.Anything, "pi_x").Return(model.PaymentLink{}, model.ErrNotFound)
		assert.ErrorIs(t, f.svc.RefundPayment(context.Background(), "pi_x", 5000), model.ErrNotFound)
	})

	t.Run("an already refunded payment changes nothing", func(t *testing.T) {
		f := newDocFixture(t)
		f.docs.EXPECT().PaymentByRef(mock.Anything, "pi_1").Return(link("refunded"), nil)
		require.NoError(t, f.svc.RefundPayment(context.Background(), "pi_1", 5000))
	})

	t.Run("a refund that a concurrent event applied while we waited changes nothing", func(t *testing.T) {
		f := newDocFixture(t)
		f.docs.EXPECT().PaymentByRef(mock.Anything, "pi_1").Return(link("paid"), nil).Once()
		f.docs.EXPECT().GetForUpdate(mock.Anything, custID, model.ParentInvoice, int64(9)).
			Return(model.BillingDocument{ID: 9, Status: model.StatusOpen, TotalCents: 5000}, nil)
		f.docs.EXPECT().PaymentByRef(mock.Anything, "pi_1").Return(link("refunded"), nil).Once()
		require.NoError(t, f.svc.RefundPayment(context.Background(), "pi_1", 5000))
	})
}

func TestRefundPaymentMirrorsToRecurringJobOnlyWhenNothingIsLeftPaid(t *testing.T) {
	paid := model.PaymentLink{PaymentID: 7, DocumentID: 9, CustomerID: custID, AmountCents: 5000, Status: "paid"}
	tests := []struct {
		name       string
		invoice    model.BillingDocument
		wantStatus model.Status
		mirrors    bool
	}{
		{"all the money back reopens the invoice and refunds the RecurringJob one",
			model.BillingDocument{ID: 9, Status: model.StatusPaid, TotalCents: 5000, AmountPaidCents: 5000}, model.StatusOpen, true},
		{"money still paid keeps the RecurringJob invoice paid",
			model.BillingDocument{ID: 9, Status: model.StatusPaid, TotalCents: 8000, AmountPaidCents: 8000}, model.StatusPartiallyPaid, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newDocFixture(t)
			sync := mocks.NewMockRecurringJobSync(t)
			f.svc.WithRecurringJob(sync)
			f.docs.EXPECT().PaymentByRef(mock.Anything, "pi_1").Return(paid, nil)
			f.docs.EXPECT().GetForUpdate(mock.Anything, custID, model.ParentInvoice, int64(9)).Return(tt.invoice, nil)
			f.docs.EXPECT().MarkPaymentRefunded(mock.Anything, int64(7), int64(9), int64(5000), tt.wantStatus).Return(nil)
			if tt.mirrors {
				expectSync(f.docs, model.SyncInvoiceRefunded, 9, true)
				sync.EXPECT().InvoiceRefunded(mock.Anything, int64(9)).Return(nil).Once()
			}
			require.NoError(t, f.svc.RefundPayment(context.Background(), "pi_1", 5000))
		})
	}

	t.Run("a failed mirror does not fail the refund", func(t *testing.T) {
		f := newDocFixture(t)
		sync := mocks.NewMockRecurringJobSync(t)
		f.svc.WithRecurringJob(sync)
		f.docs.EXPECT().PaymentByRef(mock.Anything, "pi_1").Return(paid, nil)
		f.docs.EXPECT().GetForUpdate(mock.Anything, custID, model.ParentInvoice, int64(9)).
			Return(model.BillingDocument{ID: 9, Status: model.StatusPaid, TotalCents: 5000, AmountPaidCents: 5000}, nil)
		f.docs.EXPECT().MarkPaymentRefunded(mock.Anything, int64(7), int64(9), int64(5000), model.StatusOpen).Return(nil)
		expectSync(f.docs, model.SyncInvoiceRefunded, 9, false)
		sync.EXPECT().InvoiceRefunded(mock.Anything, int64(9)).Return(errors.New("recurringjob down"))
		require.NoError(t, f.svc.RefundPayment(context.Background(), "pi_1", 5000))
	})

	t.Run("a repeated event mirrors nothing", func(t *testing.T) {
		f := newDocFixture(t)
		sync := mocks.NewMockRecurringJobSync(t) // no expectations: any call fails the test
		f.svc.WithRecurringJob(sync)
		done := paid
		done.Status = "refunded"
		f.docs.EXPECT().PaymentByRef(mock.Anything, "pi_1").Return(done, nil)
		require.NoError(t, f.svc.RefundPayment(context.Background(), "pi_1", 5000))
	})
}
