package prtr

import (
	"encoding/json"
	"errors"
	"math/big"
	"strings"
)

const (
	maxIntegerDigits  = 18
	maxFractionDigits = 20
)

// parseDecimal validates a published quantity such as "218.00000000000000" and returns its
// exact value without padding zeros ("218"). Quantities never pass through float64.
func parseDecimal(s string) (json.Number, error) {
	whole, frac, hasPoint := strings.Cut(s, ".")
	if !allDigits(whole) || (hasPoint && !allDigits(frac)) {
		return "", errors.New("invalid quantity")
	}
	whole = strings.TrimLeft(whole, "0")
	frac = strings.TrimRight(frac, "0")
	if len(whole) > maxIntegerDigits || len(frac) > maxFractionDigits {
		return "", errors.New("quantity has too many digits")
	}
	if whole == "" {
		whole = "0"
	}
	if frac == "" {
		return json.Number(whole), nil
	}
	return json.Number(whole + "." + frac), nil
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

// compareDecimals orders two normalized decimals exactly.
func compareDecimals(a, b json.Number) int {
	aw, af, _ := strings.Cut(string(a), ".")
	bw, bf, _ := strings.Cut(string(b), ".")
	if len(aw) != len(bw) {
		if len(aw) < len(bw) {
			return -1
		}
		return 1
	}
	if c := strings.Compare(aw, bw); c != 0 {
		return c
	}
	return strings.Compare(af, bf)
}

// decimalSum adds normalized decimals exactly, as integers scaled by 10^maxFractionDigits.
type decimalSum struct{ scaled big.Int }

func (d *decimalSum) add(n json.Number) {
	whole, frac, _ := strings.Cut(string(n), ".")
	var v big.Int
	v.SetString(whole+frac+strings.Repeat("0", maxFractionDigits-len(frac)), 10)
	d.scaled.Add(&d.scaled, &v)
}

func (d *decimalSum) number() json.Number {
	digits := d.scaled.String()
	if pad := maxFractionDigits + 1 - len(digits); pad > 0 {
		digits = strings.Repeat("0", pad) + digits
	}
	cut := len(digits) - maxFractionDigits
	if frac := strings.TrimRight(digits[cut:], "0"); frac != "" {
		return json.Number(digits[:cut] + "." + frac)
	}
	return json.Number(digits[:cut])
}
