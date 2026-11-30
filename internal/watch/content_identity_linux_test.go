package watch

import (
	"strings"
	"testing"
)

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

func TestContentReuseDomainsUseLongestMountAndDecodePaths(t *testing.T) {
	domains := parseContentReuseDomains(strings.NewReader("36 25 0:32 / / rw - overlay overlay rw\n" +
		"52 36 8:1 / /bench rw - ext4 /dev/vda1 rw\n" +
		"71 36 0:45 / /with\\040space rw - tmpfs tmpfs rw\n"))
	tests := []struct {
		path string
		want uint64
	}{
		{path: "/usr/local/go/src", want: 36},
		{path: "/bench/corpus/modcache", want: 52},
		{path: "/with space/source.go", want: 71},
	}
	for _, test := range tests {
		t.Run(test.path, func(t *testing.T) {
			got, ok := domains.lookup(test.path)
			if !ok || got != test.want {
				t.Fatalf("lookup(%q) = (%d, %t), want (%d, true)", test.path, got, ok, test.want)
			}
		})
	}
}

func TestContentReuseDomainsRejectMalformedMountInfo(t *testing.T) {
	for _, input := range []string{"short\n", "not-a-number 36 8:1 / /bench rw\n", "52 36 8:1 / /bad\\777 rw\n"} {
		if domains := parseContentReuseDomains(strings.NewReader(input)); len(domains.mounts) != 0 {
			t.Fatalf("parseContentReuseDomains(%q) retained %+v", input, domains.mounts)
		}
	}
}
