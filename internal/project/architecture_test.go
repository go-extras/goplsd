package project

import "testing"

func TestNormalizeArchitectureFeature(t *testing.T) {
	for _, test := range []struct {
		arch, input, want string
	}{
		{"amd64", "v1", "v1"},
		{"amd64", "v4", "v4"},
		{"amd64", "v5", ""},
		{"arm64", "v8.0,crypto,lse", "v8.0,lse,crypto"},
		{"arm64", "v8.1,lse", "v8.1"},
		{"arm64", "v9.5,lse,crypto,crypto", "v9.5,crypto"},
		{"arm64", "v9.6", ""},
		{"arm64", "v8.2,", ""},
		{"arm64", "v8.2,unknown", ""},
		{"arm64", "v8.2,crypto,,lse", ""},
	} {
		t.Run(test.arch+"/"+test.input, func(t *testing.T) {
			value, ok := NormalizeArchitectureFeature(test.arch, test.input)
			if value != test.want || ok != (test.want != "") {
				t.Fatalf("normalization = %q, %t; want %q", value, ok, test.want)
			}
		})
	}
}
