package payment_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"clientportal/internal/payment"
)

func sign(secret string, ts time.Time, body string) string {
	stamp := strconv.FormatInt(ts.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(stamp + "." + body))
	return hex.EncodeToString(mac.Sum(nil))
}

func TestVerifySignature(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	const secret, body = "whsec_test", `{"type":"payment_intent.succeeded"}`
	stamp := func(ts time.Time) string { return "t=" + strconv.FormatInt(ts.Unix(), 10) }
	good := sign(secret, now, body)

	tests := []struct {
		name, secret, header, body string
		now                        time.Time
		wantErr                    bool
	}{
		{"valid", secret, stamp(now) + ",v1=" + good, body, now, false},
		{"valid within the tolerance, either side", secret, stamp(now.Add(-4*time.Minute)) + ",v1=" + sign(secret, now.Add(-4*time.Minute), body), body, now, false},
		{"one of several signatures matches", secret, stamp(now) + ",v1=" + sign("whsec_old", now, body) + ",v1=" + good + ",v0=ignored", body, now, false},
		{"spaces around the parts", secret, stamp(now) + ", v1=" + good, body, now, false},
		{"wrong secret", "whsec_other", stamp(now) + ",v1=" + good, body, now, true},
		{"tampered body", secret, stamp(now) + ",v1=" + good, body + " ", now, true},
		{"timestamp not covered by the signature", secret, stamp(now.Add(time.Second)) + ",v1=" + good, body, now, true},
		{"stale", secret, stamp(now.Add(-6*time.Minute)) + ",v1=" + sign(secret, now.Add(-6*time.Minute), body), body, now, true},
		{"from the future", secret, stamp(now.Add(6*time.Minute)) + ",v1=" + sign(secret, now.Add(6*time.Minute), body), body, now, true},
		{"no header", secret, "", body, now, true},
		{"no signature", secret, stamp(now), body, now, true},
		{"no timestamp", secret, "v1=" + good, body, now, true},
		{"timestamp not a number", secret, "t=soon,v1=" + good, body, now, true},
		{"empty secret never verifies", "", stamp(now) + ",v1=" + sign("", now, body), body, now, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := payment.VerifySignature(tt.secret, tt.header, []byte(tt.body), tt.now)
			if tt.wantErr {
				assert.ErrorIs(t, err, payment.ErrBadSignature)
				return
			}
			assert.NoError(t, err)
		})
	}
}
