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

// IsPositive reports whether the amount is a valid strictly positive decimal string.
func (a Amount) IsPositive() bool {
	s := string(a)
	if s == "" || strings.HasPrefix(s, "-") || strings.HasPrefix(s, "+") {
		return false
	}
	dotSeen := false
	nonZeroDigit := false
	for i := range len(s) {
		ch := s[i]
		if ch == '.' {
			if dotSeen || i == 0 || i == len(s)-1 {
				return false
			}
			dotSeen = true
			continue
		}
		if ch < '0' || ch > '9' {
			return false
		}
		if ch != '0' {
			nonZeroDigit = true
		}
	}
	return nonZeroDigit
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
