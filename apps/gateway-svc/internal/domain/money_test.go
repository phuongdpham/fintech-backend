package domain

import "testing"

func TestAmount_IsZero(t *testing.T) {
	cases := []struct {
		in  Amount
		out bool
	}{
		{"", true},
		{"0", true},
		{"0.0", true},
		{"0.00", true},
		{"0.000", true},
		{"0.0000", true},
		{"1", false},
		{"0.0001", false},
		{"100.0000", false},
	}
	for _, tc := range cases {
		t.Run(string(tc.in), func(t *testing.T) {
			if got := tc.in.IsZero(); got != tc.out {
				t.Fatalf("IsZero: got %v, want %v", got, tc.out)
			}
		})
	}
}

func TestAmount_IsPositive(t *testing.T) {
	cases := []struct {
		in  Amount
		out bool
	}{
		{"1", true},
		{"0.0001", true},
		{"100.0000", true},
		{"999999999999999.9999", true},
		{"", false},
		{"0", false},
		{"0.0000", false},
		{"-10.00", false},
		{"+10.00", false},
		{"abc", false},
		{".5", false},
		{"5.", false},
		{"1.2.3", false},
		{"0.00001", false},
		{"1000000000000000.0000", false},
	}
	for _, tc := range cases {
		t.Run(string(tc.in), func(t *testing.T) {
			if got := tc.in.IsPositive(); got != tc.out {
				t.Fatalf("IsPositive: got %v, want %v", got, tc.out)
			}
		})
	}
}

func TestAmount_Canonical(t *testing.T) {
	cases := []struct {
		in   Amount
		want string
	}{
		{"100", "100.0000"},
		{"100.00", "100.0000"},
		{"100.0000", "100.0000"},
		{"00100.5", "100.5000"},
		{"0.0001", "0.0001"},
	}
	for _, tc := range cases {
		t.Run(string(tc.in), func(t *testing.T) {
			if got := tc.in.Canonical(); got != tc.want {
				t.Fatalf("Canonical: got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCurrency_Valid(t *testing.T) {
	cases := []struct {
		in  Currency
		out bool
	}{
		{"USD", true},
		{"SGD", true},
		{"EUR", true},
		{"", false},
		{"US", false},
		{"USDD", false},
		{"usd", false},
		{"123", false},
		{"U$D", false},
	}
	for _, tc := range cases {
		t.Run(string(tc.in), func(t *testing.T) {
			if got := tc.in.Valid(); got != tc.out {
				t.Fatalf("Valid: got %v, want %v", got, tc.out)
			}
		})
	}
}
