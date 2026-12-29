// Command api runs the client portal HTTP API.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"clientportal/internal/app"
	"clientportal/internal/config"
	"clientportal/internal/mail"
	"clientportal/internal/payment"
	"clientportal/internal/recurringjob"
	"clientportal/internal/service"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(log)
	if err := run(log); err != nil {
		log.Error("server stopped", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if cfg.AppEnv == "production" && len(cfg.TrustedProxies) == 0 {
		log.Warn("TRUSTED_PROXIES is empty: behind a reverse proxy every client shares one rate-limit bucket")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	poolCfg, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		return err
	}
	poolCfg.MaxConns = cfg.DBMaxConns
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return err
	}
	defer pool.Close()

	var mailer service.Mailer = mail.NewLog(log)
	if cfg.MailAPIKey != "" {
		mailer = mail.NewResend(cfg.MailAPIKey, cfg.MailFrom, "https://api.resend.com/emails")
	}

	// A nil gateway keeps the saved-card routes off; assign only when the key is set, so the interface is not a typed nil.
	var gw service.PaymentGateway
	if cfg.StripeAPIKey != "" {
		gw = payment.NewStripe(cfg.StripeAPIKey, "https://api.stripe.com").WithCurrency(cfg.StripeCurrency)
	}

	// A nil client leaves the RecurringJob_Go sync and /visits off.
	var rj *recurringjob.Client
	if cfg.RecurringJobURL != "" {
		// At least 2: a booking holds the staff schedule on one connection while it is mirrored on another.
		rjPool, err := recurringjob.Dial(ctx, cfg.RecurringJobURL, cfg.RecurringJobSchema, max(cfg.DBMaxConns, 2))
		if err != nil {
			return err
		}
		defer rjPool.Close()
		rj = recurringjob.New(rjPool, pool, cfg.Hours.Loc, cfg.QueryTimeout).WithAPI(cfg.RecurringJobAPIURL, cfg.RecurringJobSchema, cfg.RecurringJobAPIKey)
	}

	gin.SetMode(gin.ReleaseMode)
	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           app.New(pool, cfg, log, gw, mailer, rj),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	// Places each recurring job as its date comes due; safe beside other instances (rows are locked).
	jobs := app.NewBookings(pool, cfg, mailer)
	if rj != nil {
		jobs.WithRecurringJob(rj).WithStaffSchedule(rj)
	}
	go func() {
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if err := jobs.GenerateDue(ctx); err != nil && ctx.Err() == nil {
					log.Error("recurring jobs", "err", err)
				}
			}
		}
	}()

	// Retries what did not reach RecurringJob_Go and learns which visits staff moved there. Its own goroutine, so a slow RecurringJob cannot hold up the jobs above.
	if rj != nil {
		go func() {
			tick := time.NewTicker(time.Minute)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
					if err := jobs.RetrySyncs(ctx); err != nil && ctx.Err() == nil {
						log.Error("recurringjob retries", "err", err)
					}
					if err := jobs.FollowMoves(ctx); err != nil && ctx.Err() == nil {
						log.Error("recurringjob moves", "err", err)
					}
				}
			}
		}()
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", srv.Addr)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-ctx.Done():
	}

	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return err
	}
	log.Info("shutdown complete")
	return nil
}
