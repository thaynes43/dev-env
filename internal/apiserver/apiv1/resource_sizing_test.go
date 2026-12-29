package apiv1

import "testing"

func TestMemoryLimitMatchesCanonicalResourceQuantities(t *testing.T) {
	for _, tc := range []struct {
		quantity string
		limit    int64
		match    bool
	}{
		{"10G", 9999998976, true},
		{"10G", 9999994880, false},
		{"10e9", 9999998976, true},
		{"8Gi", 8 << 30, true},
		{"8192Mi", 8 << 30, true},
		{"10GiB", 10 << 30, false},
		{"1e10000000000", 1, false},
		{"NaN", 1, false},
		{"0", 1, false},
	} {
		reading := MemoryReading{LimitBytes: tc.limit}
		if got := reading.LimitMatches(tc.quantity); got != tc.match {
			t.Errorf("limit %d vs %q = %t, want %t", tc.limit, tc.quantity, got, tc.match)
		}
	}
}
