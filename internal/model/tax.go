package model

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// TaxRate is a sales tax rate in ten-thousandths of a percent, so 8.25% is 82500. The zero value is no tax.
type TaxRate int64

const taxRateOne = 1_000_000 // 100%

var taxRateText = regexp.MustCompile(`^\d{1,2}(\.\d{1,4})?$`)

// ParseTaxRate reads a percentage such as "8.25": 0 to 99.9999, with at most four decimals.
func ParseTaxRate(s string) (TaxRate, error) {
	if !taxRateText.MatchString(s) {
		return 0, fmt.Errorf("%q is not a percentage from 0 to 99.9999", s)
	}
	whole, frac, _ := strings.Cut(s, ".")
	n, err := strconv.ParseInt(whole+(frac + "0000")[:4], 10, 64)
	return TaxRate(n), err
}

// On is the tax on a subtotal, rounded half up to the cent.
func (r TaxRate) On(subtotalCents int64) int64 {
	// Split so that a huge subtotal cannot overflow.
	return subtotalCents/taxRateOne*int64(r) + (subtotalCents%taxRateOne*int64(r)+taxRateOne/2)/taxRateOne
}
