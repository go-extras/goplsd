package watch

import "testing"

func TestLinuxKernelAtLeast613(t *testing.T) {
	tests := []struct {
		release string
		want    bool
	}{
		{"6.12.99", false},
		{"6.13.0", true},
		{"6.17.0-1017-oem", true},
		{"7.0.0", true},
		{"5.15.0", false},
		{"6", false},
		{"unknown", false},
	}
	for _, test := range tests {
		t.Run(test.release, func(t *testing.T) {
			if got := linuxKernelAtLeast613(test.release); got != test.want {
				t.Fatalf("linuxKernelAtLeast613(%q) = %t, want %t", test.release, got, test.want)
			}
		})
	}
}
