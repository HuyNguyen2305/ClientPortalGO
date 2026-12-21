package payment

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"
)

// webhookTolerance is how far a signed event's timestamp may be from now; it limits replaying a captured event.
const webhookTolerance = 5 * time.Minute

// ErrBadSignature is a webhook body that Stripe did not sign with our secret, or a stale or malformed signature header.
var ErrBadSignature = errors.New("invalid stripe signature")

// VerifySignature checks a Stripe-Signature header (https://docs.stripe.com/webhooks#verify-manually): an HMAC-SHA256
// of "<timestamp>.<body>" under the endpoint's signing secret, within webhookTolerance of now. Any one of the header's
// v1 signatures may match, because Stripe sends several while a secret is being rotated.
func VerifySignature(secret, header string, body []byte, now time.Time) error {
	var ts string
	var sigs []string
	for _, part := range strings.Split(header, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		switch {
		case !ok:
		case k == "t":
			ts = v
		case k == "v1":
			sigs = append(sigs, v)
		}
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || len(sigs) == 0 || secret == "" {
		return ErrBadSignature
	}
	if age := now.Sub(time.Unix(sec, 0)); age > webhookTolerance || age < -webhookTolerance {
		return ErrBadSignature
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "."))
	mac.Write(body)
	want := []byte(hex.EncodeToString(mac.Sum(nil)))
	for _, s := range sigs {
		if hmac.Equal([]byte(s), want) {
			return nil
		}
	}
	return ErrBadSignature
}
