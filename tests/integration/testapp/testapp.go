//go:build integration

// Package testapp runs the real API wiring against a throwaway database.
package testapp

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"clientportal/internal/app"
	"clientportal/internal/config"
	"clientportal/internal/model"
	"clientportal/internal/recurringjob"
	"clientportal/internal/service"
	"clientportal/tests/integration/testdb"
)

// App is the API under test plus direct database access for setup and assertions.
type App struct {
	Handler http.Handler
	Pool    *pgxpool.Pool
	Gateway *FakeGateway
	Mailer  *FakeMailer
	Jobs    *service.BookingService // its GenerateDue and RetrySyncs are what the tickers in main call
	// RJ is the RecurringJob_Go tenant schema (named RJSchema) inside the same throwaway database; nil unless
	// the app came from NewWithRecurringJob.
	RJ *pgxpool.Pool
	// RJAPI answers for RecurringJob_Go's HTTP API; while nil, staff have no visits.
	RJAPI atomic.Pointer[http.HandlerFunc]
}

// WebhookSecret is the Stripe signing secret the test API runs with.
const WebhookSecret = "whsec_test"

// SignedWebhook sends body to POST /webhooks/stripe, signed like Stripe signs it at time ts. A secret other than
// WebhookSecret makes the signature wrong.
func (a *App) SignedWebhook(t *testing.T, secret string, ts time.Time, body string) *httptest.ResponseRecorder {
	t.Helper()
	mac := hmac.New(sha256.New, []byte(secret))
	stamp := strconv.FormatInt(ts.Unix(), 10)
	mac.Write([]byte(stamp + "." + body))
	req := httptest.NewRequest(http.MethodPost, "/webhooks/stripe", strings.NewReader(body))
	req.Header.Set("Stripe-Signature", "t="+stamp+",v1="+hex.EncodeToString(mac.Sum(nil)))
	rec := httptest.NewRecorder()
	a.Handler.ServeHTTP(rec, req)
	return rec
}

// RJAPIKey is the key the test portal sends to RecurringJob_Go's API.
const RJAPIKey = "test-visits-key"

// RJSchema is the RecurringJob_Go tenant schema NewWithRecurringJob creates.
const RJSchema = "rj"

// Mail is one email the fake mailer was asked to send.
type Mail struct{ To, Subject, Body string }

// FakeMailer records emails instead of sending them.
type FakeMailer struct {
	Sent []Mail
	Err  error // makes every send fail
}

func (m *FakeMailer) Send(_ context.Context, to, subject, body string) error {
	if m.Err != nil {
		return m.Err
	}
	m.Sent = append(m.Sent, Mail{to, subject, body})
	return nil
}

// ResetURL is the reset link base the test API puts in emails.
const ResetURL = "https://portal.test/reset"

// LastToken returns the reset token in the most recent email, failing the test when there is none.
func (m *FakeMailer) LastToken(t *testing.T) string {
	t.Helper()
	if len(m.Sent) == 0 {
		t.Fatal("no email was sent")
	}
	_, token, ok := strings.Cut(m.Sent[len(m.Sent)-1].Body, ResetURL+"?token=")
	if !ok {
		t.Fatalf("no reset link in %q", m.Sent[len(m.Sent)-1].Body)
	}
	token, _, _ = strings.Cut(token, "\n")
	return token
}

// Hours are the opening hours the test API runs with: 07:00 to 17:00 every day, a 15-minute
// grid, 90 days ahead, Chicago time.
var Hours = func() model.Hours {
	loc, err := time.LoadLocation("America/Chicago")
	if err != nil {
		panic(err)
	}
	return model.Hours{Loc: loc, Open: 7 * 60, Close: 17 * 60, Step: 15, HorizonDays: 90, LeadHours: 24}
}()

// New starts the API on a fresh, migrated database.
func New(t *testing.T) *App { return build(t, "", 0) }

// NewWithTax is New with a sales tax rate.
func NewWithTax(t *testing.T, rate model.TaxRate) *App { return build(t, "", rate) }

// NewWithRecurringJob is New plus a RecurringJob_Go tenant schema built from the SQL files in migrationsDir (that
// repo's migrations folder), with the sync switched on.
func NewWithRecurringJob(t *testing.T, migrationsDir string) *App { return build(t, migrationsDir, 0) }

func build(t *testing.T, rjMigrations string, tax model.TaxRate) *App {
	t.Helper()
	gin.SetMode(gin.TestMode)
	pool := testdb.New(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := config.Config{StripeWebhookSecret: WebhookSecret, AdminAPIKey: AdminKey, QueryTimeout: 5 * time.Second, SessionTTL: time.Hour, ResetURLBase: ResetURL, Hours: Hours, MaxLiveBookings: 3, TaxRate: tax}
	gw := &FakeGateway{Cards: map[string][]model.Card{}, Charges: map[string]int64{}}
	mailer := &FakeMailer{}
	a := &App{Pool: pool, Gateway: gw, Mailer: mailer, Jobs: app.NewBookings(pool, cfg, mailer)}
	var rj *recurringjob.Client
	if rjMigrations != "" {
		createRecurringJobSchema(t, pool, rjMigrations)
		var err error
		if a.RJ, err = recurringjob.Dial(t.Context(), pool.Config().ConnString(), RJSchema, 2); err != nil {
			t.Fatalf("dial recurringjob: %v", err)
		}
		t.Cleanup(a.RJ.Close)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if h := a.RJAPI.Load(); h != nil {
				h.ServeHTTP(w, r)
				return
			}
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		}))
		t.Cleanup(srv.Close)
		rj = recurringjob.New(a.RJ, pool, Hours.Loc, cfg.QueryTimeout).WithAPI(srv.URL, RJSchema, RJAPIKey)
		a.Jobs.WithRecurringJob(rj).WithStaffSchedule(rj)
	}
	a.Handler = app.New(pool, cfg, log, gw, mailer, rj)
	return a
}

// createRecurringJobSchema applies RecurringJob_Go's migrations, in file order, into the schema RJSchema.
func createRecurringJobSchema(t *testing.T, pool *pgxpool.Pool, dir string) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no RecurringJob_Go migrations in %s: %v", dir, err)
	}
	sort.Strings(files)
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	for _, q := range []string{"CREATE SCHEMA " + RJSchema, "SET LOCAL search_path TO " + RJSchema + ", public"} {
		if _, err := tx.Exec(t.Context(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, f := range files {
		sql, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		if _, err := tx.Exec(t.Context(), string(sql)); err != nil {
			t.Fatalf("apply %s: %v", filepath.Base(f), err)
		}
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

// FakeGateway is an in-memory payment gateway: no network, no Stripe key.
type FakeGateway struct {
	Cards   map[string][]model.Card // by gateway customer id
	Charges map[string]int64        // amount by idempotency key: a repeated key charges once, like Stripe
	Decline bool                    // makes every new charge fail
	// NeedAction makes every new charge wait for the cardholder's bank, like 3-D Secure: Authenticate finishes it.
	NeedAction bool
	Intents    map[string]model.PaymentIntent // by intent id
}

func (g *FakeGateway) Charge(_ context.Context, gid, cardID string, amountCents, invoiceID int64, key string) (string, error) {
	id := "pi_" + key
	if _, seen := g.Charges[key]; seen {
		return id, nil
	}
	if g.Decline {
		return "", fmt.Errorf("%w: card declined", model.ErrPaymentFailed)
	}
	if g.Intents == nil {
		g.Intents = map[string]model.PaymentIntent{}
	}
	intent := model.PaymentIntent{ID: id, Status: "succeeded", AmountCents: amountCents, GatewayCustomer: gid, CardID: cardID, InvoiceID: invoiceID}
	if g.NeedAction {
		intent.Status = "requires_action"
		g.Intents[id] = intent
		return "", &model.ActionRequired{IntentID: id, ClientSecret: "secret_" + key}
	}
	g.Intents[id] = intent
	g.Charges[key] = amountCents
	return id, nil
}

// Authenticate is the cardholder confirming intent id with their bank: the charge goes through.
func (g *FakeGateway) Authenticate(id string) {
	intent := g.Intents[id]
	intent.Status = "succeeded"
	g.Intents[id] = intent
	g.Charges[strings.TrimPrefix(id, "pi_")] = intent.AmountCents
}

func (g *FakeGateway) GetIntent(_ context.Context, id string) (model.PaymentIntent, error) {
	intent, ok := g.Intents[id]
	if !ok {
		return model.PaymentIntent{}, fmt.Errorf("fake gateway: no intent %s", id)
	}
	return intent, nil
}

// Refund takes the charge back, so Charges holds only what the customer still paid.
func (g *FakeGateway) Refund(_ context.Context, _, key string) error {
	delete(g.Charges, key)
	return nil
}

func (g *FakeGateway) CreateCustomer(_ context.Context, customerID int64) (string, error) {
	return "cus_" + strconv.FormatInt(customerID, 10), nil
}

func (g *FakeGateway) CreateSetupIntent(_ context.Context, gid string) (string, error) {
	return "seti_secret_" + gid, nil
}

func (g *FakeGateway) ListCards(_ context.Context, gid string) ([]model.Card, error) {
	return g.Cards[gid], nil
}

func (g *FakeGateway) DetachCard(_ context.Context, cardID string) error {
	for gid, cards := range g.Cards {
		for i, c := range cards {
			if c.ID == cardID {
				g.Cards[gid] = append(cards[:i:i], cards[i+1:]...)
			}
		}
	}
	return nil
}

// AdminKey is the X-Admin-Key the test API accepts; Do sends it on every request.
const AdminKey = "test-admin-key"

// Do sends a request. customerID 0 sends no X-Customer-ID header; body nil sends no body.
func (a *App) Do(t *testing.T, method, path string, customerID int64, body any) *httptest.ResponseRecorder {
	t.Helper()
	return a.DoWith(t, method, path, customerID, body, nil)
}

// DoWith is Do plus extra request headers.
func (a *App) DoWith(t *testing.T, method, path string, customerID int64, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != nil {
		if raw, ok := body.(string); ok {
			r = bytes.NewBufferString(raw)
		} else {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			r = bytes.NewReader(b)
		}
	}
	req := httptest.NewRequest(method, path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Admin-Key", AdminKey)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if customerID != 0 {
		// Customer routes read the bearer token, staff routes read X-Customer-ID; send both.
		req.Header.Set("X-Customer-ID", strconv.FormatInt(customerID, 10))
		req.Header.Set("Authorization", "Bearer "+a.Session(t, customerID, time.Hour))
	}
	rec := httptest.NewRecorder()
	a.Handler.ServeHTTP(rec, req)
	return rec
}

// Session inserts a login session for the customer straight into the database and returns its token.
// A negative ttl makes it already expired.
func (a *App) Session(t *testing.T, customerID int64, ttl time.Duration) string {
	t.Helper()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("token: %v", err)
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(token))
	_, err := a.Pool.Exec(context.Background(),
		`INSERT INTO sessions (token_hash, customer_id, expires_at) VALUES ($1, $2, now() + $3 * interval '1 second')`,
		sum[:], customerID, int64(ttl/time.Second))
	if err != nil {
		t.Fatalf("insert session: %v", err)
	}
	return token
}

// Decode unmarshals the response body.
func Decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return v
}
