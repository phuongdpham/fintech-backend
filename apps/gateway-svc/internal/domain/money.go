package domain

import "strings"

// Amount is a decimal money value carried as a string at NUMERIC(19,4) wire scale.
type Amount string

func (a Amount) String() string { return string(a) }

// IsZero reports whether the amount is empty or canonically zero.
func (a Amount) IsZero() bool {
	switch a {
	case "", "0", "0.0", "0.00", "0.000", "0.0000":
		return true
	}
	return false
}

// IsPositive reports whether the amount is a valid strictly positive NUMERIC(19,4) decimal string.
func (a Amount) IsPositive() bool {
	intPart, fracPart, ok := parseUnsignedDecimal(string(a))
	if !ok {
		return false
	}
	if len(intPart) > 15 || len(fracPart) > 4 {
		return false
	}
	for i := range len(intPart) {
		if intPart[i] != '0' {
			return true
		}
	}
	for i := range len(fracPart) {
		if fracPart[i] != '0' {
			return true
		}
	}
	return false
}

// Canonical returns the amount normalized to fixed 4-decimal scale (e.g. "100.00" -> "100.0000").
// Invalid amounts are returned unchanged.
func (a Amount) Canonical() string {
	intPart, fracPart, ok := parseUnsignedDecimal(string(a))
	if !ok || len(intPart) > 15 || len(fracPart) > 4 {
		return string(a)
	}
	padded := fracPart + strings.Repeat("0", 4-len(fracPart))
	return intPart + "." + padded
}

func parseUnsignedDecimal(s string) (intPart, fracPart string, ok bool) {
	if s == "" || strings.HasPrefix(s, "-") || strings.HasPrefix(s, "+") {
		return "", "", false
	}
	before, after, hasDot := strings.Cut(s, ".")
	if before == "" || (hasDot && after == "") {
		return "", "", false
	}
	if !allDigits(before) || (hasDot && !allDigits(after)) {
		return "", "", false
	}
	trimmed := strings.TrimLeft(before, "0")
	if trimmed == "" {
		trimmed = "0"
	}
	return trimmed, after, true
}

func allDigits(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// Currency is an ISO-4217 three-letter uppercase alphabetic code.
type Currency string

func (c Currency) String() string { return string(c) }

func (c Currency) Valid() bool {
	if len(c) != 3 {
		return false
	}
	for i := range 3 {
		ch := c[i]
		if ch < 'A' || ch > 'Z' {
			return false
		}
	}
	return true
}
