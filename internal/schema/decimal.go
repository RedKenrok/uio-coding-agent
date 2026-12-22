package schema

import (
	"encoding/json"
	"math/big"
	"strings"
)

// decimal is a JSON number reduced to its exact value: a sign, the significant digits without leading or trailing zeros, and a power of ten. Two spellings of one value, such as 1.0, 10e-1 and 1, reduce to the same decimal, and no spelling loses digits the way float64 does.
type decimal struct {
	negative bool
	// digits is empty for zero.
	digits string
	// exponent is the power of ten that digits is multiplied by. It is a big.Int, because an exponent such as 1e99999999999999999999 is valid JSON.
	exponent *big.Int
}

// parseDecimal reduces a number that the JSON decoder accepted. Its work grows with the length of the text, never with the size of the exponent.
func parseDecimal(number json.Number) (decimal, bool) {
	text := string(number)
	result := decimal{exponent: new(big.Int)}
	if rest, found := strings.CutPrefix(text, "-"); found {
		result.negative, text = true, rest
	}
	mantissa, exponentText, hasExponent := strings.Cut(strings.ToLower(text), "e")
	whole, fraction, _ := strings.Cut(mantissa, ".")
	if hasExponent {
		if _, ok := result.exponent.SetString(strings.TrimPrefix(exponentText, "+"), 10); !ok {
			return decimal{}, false
		}
	}
	digits := strings.TrimLeft(whole+fraction, "0")
	result.exponent.Sub(result.exponent, big.NewInt(int64(len(fraction))))
	trimmed := strings.TrimRight(digits, "0")
	result.exponent.Add(result.exponent, big.NewInt(int64(len(digits)-len(trimmed))))
	result.digits = trimmed
	if result.digits == "" {
		// Zero has one form, whatever its sign or exponent.
		return decimal{exponent: new(big.Int)}, true
	}
	return result, true
}

// integer reports whether the value has no fractional part, as JSON Schema defines an integer: 1.0 and 1e400 are integers, 1.5 and 1e-500 are not.
func (value decimal) integer() bool {
	return value.digits == "" || value.exponent.Sign() >= 0
}

// equal reports whether two decimals hold the same value.
func (value decimal) equal(other decimal) bool {
	return value.negative == other.negative && value.digits == other.digits && value.exponent.Cmp(other.exponent) == 0
}
