package httpapi

import "testing"

func TestFormatMicroUSDT(t *testing.T) {
	for micro, want := range map[int64]string{0: "0", 25_000_000: "25", 1_500_000: "1.5", 2_000_000_001: "2000.000001", -500_000: "-0.5"} {
		if got := formatMicroUSDT(micro); got != want {
			t.Errorf("formatMicroUSDT(%d) = %q, want %q", micro, got, want)
		}
	}
	if got := shortTxID("0123456789abcdef"); got != "01234567…cdef" {
		t.Errorf("shortTxID = %q", got)
	}
}
