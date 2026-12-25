// Package config loads runtime settings from environment variables.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // BUSINESS_TZ must resolve on hosts without a zoneinfo database (Windows, scratch images)

	"clientportal/internal/model"
)

// Config holds the settings the API needs at startup.
type Config struct {
	DatabaseURL  string
	AdminAPIKey  string
	Port         string
	DBMaxConns   int32
	QueryTimeout time.Duration
	// SessionTTL is how long a login stays valid.
	SessionTTL time.Duration
	// MailAPIKey switches reset emails from the log to the mail provider; MailFrom is the sender address.
	MailAPIKey string
	MailFrom   string
	// StripeAPIKey switches the saved-card and card-payment routes on; empty leaves them off.
	StripeAPIKey string
	// StripeWebhookSecret (whsec_...) switches POST /webhooks/stripe on, which books card payments the bank confirmed
	// after the customer left. It needs StripeAPIKey; empty leaves the route off.
	StripeWebhookSecret string
	// StripeCurrency is the lower-case ISO code card payments are charged in, from STRIPE_CURRENCY; empty means US
	// dollars. It must be a two-decimal currency, because amounts are whole cents, and it needs StripeAPIKey.
	StripeCurrency string
	// RecurringJobURL and RecurringJobSchema switch the RecurringJob_Go sync on: the database that holds
	// its tenant schema, and the one schema to write to. Empty leaves the sync off.
	RecurringJobURL    string
	RecurringJobSchema string
	// RecurringJobAPIURL is RecurringJob_Go's HTTP API, asked for the times staff jobs hold, without a trailing slash.
	// Empty: the portal goes by its own bookings only.
	RecurringJobAPIURL string
	// RecurringJobAPIKey is the portal's key for that API; required with RecurringJobAPIURL.
	RecurringJobAPIKey string
	// ResetURLBase is the front-end page a reset email links to; the token is appended as ?token=.
	ResetURLBase string
	// AppEnv is "production" or anything else; production refuses to start without a mail provider.
	AppEnv string
	// TrustedProxies are the proxy IPs or CIDRs whose X-Forwarded-For header is believed; empty trusts none.
	TrustedProxies []string
	Hours          model.Hours
	// MaxLiveBookings is how many upcoming bookings one customer may hold.
	MaxLiveBookings int
	// TaxRate is the sales tax added to every new estimate and invoice, from TAX_RATE; zero adds none.
	TaxRate model.TaxRate
}

// schemaName is the pattern RecurringJob_Go accepts for a tenant schema.
var schemaName = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

var currencyCode = regexp.MustCompile(`^[a-z]{3}$`)

// notTwoDecimal are the currencies Stripe does not count in hundredths: the zero-decimal ones (a charge of 500 is 500
// units, not 5.00) and the three-decimal ones. The portal's amounts are whole cents, so they would charge the wrong sum.
var notTwoDecimal = map[string]struct{}{
	"bif": {}, "clp": {}, "djf": {}, "gnf": {}, "jpy": {}, "kmf": {}, "krw": {}, "mga": {}, "pyg": {}, "rwf": {},
	"ugx": {}, "vnd": {}, "vuv": {}, "xaf": {}, "xof": {}, "xpf": {},
	"bhd": {}, "iqd": {}, "jod": {}, "kwd": {}, "lyd": {}, "omr": {}, "tnd": {},
}

// minAdminKeyLen rejects placeholder keys such as "change-me".
const minAdminKeyLen = 32

// Load reads the environment. An empty variable means "use the default".
func Load() (Config, error) {
	cfg := Config{
		DatabaseURL:         os.Getenv("DATABASE_URL"),
		AdminAPIKey:         os.Getenv("ADMIN_API_KEY"),
		Port:                "8080",
		DBMaxConns:          10,
		QueryTimeout:        5 * time.Second,
		SessionTTL:          30 * 24 * time.Hour,
		MailAPIKey:          os.Getenv("MAIL_API_KEY"),
		MailFrom:            os.Getenv("MAIL_FROM"),
		StripeAPIKey:        strings.TrimSpace(os.Getenv("STRIPE_API_KEY")),
		StripeWebhookSecret: strings.TrimSpace(os.Getenv("STRIPE_WEBHOOK_SECRET")),
		StripeCurrency:      strings.ToLower(strings.TrimSpace(os.Getenv("STRIPE_CURRENCY"))),
		RecurringJobURL:     os.Getenv("RECURRINGJOB_DATABASE_URL"),
		RecurringJobSchema:  os.Getenv("RECURRINGJOB_SCHEMA"),
		RecurringJobAPIURL:  strings.TrimRight(os.Getenv("RECURRINGJOB_API_URL"), "/"),
		RecurringJobAPIKey:  strings.TrimSpace(os.Getenv("RECURRINGJOB_API_KEY")),
		ResetURLBase:        envOr("RESET_URL_BASE", "http://localhost:3000/reset-password"),
		AppEnv:              os.Getenv("APP_ENV"),
	}
	if v := os.Getenv("TRUSTED_PROXIES"); v != "" {
		cfg.TrustedProxies = strings.Split(v, ",")
	}
	if cfg.DatabaseURL == "" {
		return Config{}, errors.New("DATABASE_URL is required")
	}
	if cfg.AdminAPIKey == "" {
		return Config{}, errors.New("ADMIN_API_KEY is required")
	}
	if len(cfg.AdminAPIKey) < minAdminKeyLen {
		return Config{}, fmt.Errorf("ADMIN_API_KEY must be at least %d characters", minAdminKeyLen)
	}
	if v := os.Getenv("PORT"); v != "" {
		cfg.Port = v
	}
	if v := os.Getenv("DB_MAX_CONNS"); v != "" {
		n, err := strconv.ParseInt(v, 10, 32)
		if err != nil || n <= 0 {
			return Config{}, fmt.Errorf("DB_MAX_CONNS must be a positive integer, got %q", v)
		}
		cfg.DBMaxConns = int32(n)
	}
	if v := os.Getenv("QUERY_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return Config{}, fmt.Errorf("QUERY_TIMEOUT must be a positive duration, got %q", v)
		}
		cfg.QueryTimeout = d
	}
	if cfg.AppEnv == "production" && cfg.MailAPIKey == "" {
		return Config{}, errors.New("MAIL_API_KEY is required when APP_ENV is production")
	}
	if cfg.MailAPIKey != "" && cfg.MailFrom == "" {
		return Config{}, errors.New("MAIL_FROM is required when MAIL_API_KEY is set")
	}
	// A publishable key (pk_) or a typo would switch the routes on and fail only at the first card call.
	if k := cfg.StripeAPIKey; k != "" && !strings.HasPrefix(k, "sk_") && !strings.HasPrefix(k, "rk_") {
		return Config{}, errors.New("STRIPE_API_KEY must be a secret key starting with sk_ or rk_")
	}
	if cur := cfg.StripeCurrency; cur != "" {
		if !currencyCode.MatchString(cur) {
			return Config{}, errors.New("STRIPE_CURRENCY must be a three-letter currency code such as usd")
		}
		if _, odd := notTwoDecimal[cur]; odd {
			return Config{}, fmt.Errorf("STRIPE_CURRENCY %s does not have two decimals; amounts are whole cents, so only two-decimal currencies work", cur)
		}
		if cfg.StripeAPIKey == "" {
			return Config{}, errors.New("STRIPE_API_KEY is required when STRIPE_CURRENCY is set")
		}
	}
	if s := cfg.StripeWebhookSecret; s != "" {
		if !strings.HasPrefix(s, "whsec_") {
			return Config{}, errors.New("STRIPE_WEBHOOK_SECRET must be a signing secret starting with whsec_")
		}
		if cfg.StripeAPIKey == "" {
			return Config{}, errors.New("STRIPE_API_KEY is required when STRIPE_WEBHOOK_SECRET is set")
		}
	}
	if cfg.RecurringJobURL == "" && cfg.RecurringJobSchema != "" { // a mistyped URL variable would leave the sync off silently
		return Config{}, errors.New("RECURRINGJOB_DATABASE_URL is required when RECURRINGJOB_SCHEMA is set")
	}
	if cfg.RecurringJobURL != "" && !schemaName.MatchString(cfg.RecurringJobSchema) {
		return Config{}, errors.New("RECURRINGJOB_SCHEMA must be a lowercase schema name when RECURRINGJOB_DATABASE_URL is set")
	}
	if v := cfg.RecurringJobAPIURL; v != "" {
		if u, err := url.Parse(v); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return Config{}, errors.New("RECURRINGJOB_API_URL must be an http or https address")
		}
		if cfg.RecurringJobURL == "" {
			return Config{}, errors.New("RECURRINGJOB_DATABASE_URL is required when RECURRINGJOB_API_URL is set")
		}
		if cfg.RecurringJobAPIKey == "" {
			return Config{}, errors.New("RECURRINGJOB_API_KEY is required when RECURRINGJOB_API_URL is set")
		}
	}
	if v := os.Getenv("SESSION_TTL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return Config{}, fmt.Errorf("SESSION_TTL must be a positive duration, got %q", v)
		}
		cfg.SessionTTL = d
	}
	hours, err := loadHours()
	if err != nil {
		return Config{}, err
	}
	cfg.Hours = hours
	if cfg.MaxLiveBookings, err = positiveInt("BOOKING_MAX_LIVE", "3"); err != nil {
		return Config{}, err
	}
	if cfg.TaxRate, err = model.ParseTaxRate(envOr("TAX_RATE", "0")); err != nil {
		return Config{}, fmt.Errorf("TAX_RATE: %w", err)
	}
	return cfg, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func clockMinutes(key, def string) (int, error) {
	t, err := time.Parse("15:04", envOr(key, def))
	if err != nil {
		return 0, fmt.Errorf("%s must be HH:MM", key)
	}
	return t.Hour()*60 + t.Minute(), nil
}

func positiveInt(key, def string) (int, error) {
	n, err := strconv.Atoi(envOr(key, def))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer", key)
	}
	return n, nil
}

// loadHours reads the booking settings: BUSINESS_TZ, BOOKING_OPEN, BOOKING_CLOSE,
// BOOKING_STEP_MINUTES, BOOKING_HORIZON_DAYS and JOB_LEAD_HOURS.
func loadHours() (model.Hours, error) {
	var h model.Hours
	var err error
	if h.Loc, err = time.LoadLocation(envOr("BUSINESS_TZ", "America/Chicago")); err != nil {
		return h, fmt.Errorf("BUSINESS_TZ: %w", err)
	}
	if h.Open, err = clockMinutes("BOOKING_OPEN", "07:00"); err != nil {
		return h, err
	}
	if h.Close, err = clockMinutes("BOOKING_CLOSE", "17:00"); err != nil {
		return h, err
	}
	if h.Close <= h.Open {
		return h, errors.New("BOOKING_CLOSE must be after BOOKING_OPEN")
	}
	if h.Step, err = positiveInt("BOOKING_STEP_MINUTES", "15"); err != nil {
		return h, err
	}
	// Service durations are multiples of 15, so the grid must be too.
	if h.Step%15 != 0 {
		return h, errors.New("BOOKING_STEP_MINUTES must be a multiple of 15")
	}
	if h.HorizonDays, err = positiveInt("BOOKING_HORIZON_DAYS", "90"); err != nil {
		return h, err
	}
	if h.LeadHours, err = positiveInt("JOB_LEAD_HOURS", "24"); err != nil {
		return h, err
	}
	return h, nil
}
