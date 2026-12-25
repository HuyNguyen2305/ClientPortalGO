// Package app wires repositories, services and the router; main and the integration tests share it.
package app

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"clientportal/internal/config"
	"clientportal/internal/handler"
	"clientportal/internal/payment"
	"clientportal/internal/recurringjob"
	"clientportal/internal/repository"
	"clientportal/internal/service"
)

// New returns the HTTP handler for the whole API. gw may be nil, which switches the saved-cards routes off;
// rj may be nil, which leaves RecurringJob_Go unconnected.
func New(pool *pgxpool.Pool, cfg config.Config, log *slog.Logger, gw service.PaymentGateway, mailer service.Mailer, rj *recurringjob.Client) http.Handler {
	queryTimeout := cfg.QueryTimeout
	customers := repository.NewCustomers(pool, queryTimeout)
	locations := repository.NewLocations(pool, queryTimeout)
	documents := docRepo{repository.NewBillingDocuments(pool, queryTimeout)}
	services := repository.NewServices(pool, queryTimeout)
	invoices := service.NewBillingDocumentService(documents, locations, businessNow(cfg)).WithTax(cfg.TaxRate)
	bookings := NewBookings(pool, cfg, mailer)
	catalog := service.NewCatalog(services)
	// A nil client stays a nil interface, so the services and routes see "not connected".
	var visits service.VisitLister
	if rj != nil {
		invoices.WithRecurringJob(rj)
		bookings.WithRecurringJob(rj).WithStaffSchedule(rj)
		catalog.WithRecurringJob(rj)
		visits = rj
	}
	var paymentMethods *service.PaymentMethodService
	var stripeWebhook handler.SignatureVerifier
	if gw != nil {
		paymentMethods = service.NewPaymentMethodService(customers, gw, invoices)
		if cfg.StripeWebhookSecret != "" {
			stripeWebhook = func(header string, body []byte) error {
				return payment.VerifySignature(cfg.StripeWebhookSecret, header, body, time.Now())
			}
		}
	}
	return handler.NewRouter(handler.Deps{
		Log:            log,
		AdminKey:       cfg.AdminAPIKey,
		Ping:           pool.Ping,
		Customers:      service.NewCustomerService(customers),
		Auth:           service.NewAuthService(repository.NewAuth(pool, queryTimeout), mailer, cfg.ResetURLBase, cfg.SessionTTL, time.Now),
		Locations:      service.NewLocationService(locations),
		Documents:      invoices,
		Catalog:        catalog,
		Bookings:       bookings,
		Visits:         visits,
		PaymentMethods: paymentMethods,
		StripeWebhook:  stripeWebhook,
		TrustedProxies: cfg.TrustedProxies,
	})
}

// businessNow is the clock the app runs on. Dates are business-local, like bookings: a UTC server must
// not date an evening conversion tomorrow.
func businessNow(cfg config.Config) func() time.Time {
	return func() time.Time { return time.Now().In(cfg.Hours.Loc) }
}

// NewBookings returns the booking service; main also runs its GenerateDue and RetrySyncs on timers. mailer announces
// recurring jobs that could not be placed.
func NewBookings(pool *pgxpool.Pool, cfg config.Config, mailer service.Mailer) *service.BookingService {
	q := cfg.QueryTimeout
	return service.NewBookingService(docRepo{repository.NewBillingDocuments(pool, q)}, repository.NewLocations(pool, q),
		repository.NewServices(pool, q), repository.NewCustomers(pool, q), mailer, cfg.Hours, cfg.MaxLiveBookings, businessNow(cfg)).WithTax(cfg.TaxRate)
}

// docRepo adapts the repository's WithTx to the service interface, so the repository
// package never imports the service package.
type docRepo struct{ *repository.BillingDocuments }

func (r docRepo) WithTx(ctx context.Context, fn func(service.BillingDocumentRepository) error) error {
	return r.BillingDocuments.WithTx(ctx, func(tx *repository.BillingDocuments) error {
		return fn(docRepo{tx})
	})
}
