package projects

import "testing"

func TestSlugify(t *testing.T) {
	cases := map[string]string{
		"My Demo App!":   "my-demo-app",
		"  payments_v2 ": "payments-v2",
		"!!!":            "",
		"order-service":  "order-service",
	}
	for in, want := range cases {
		if got := slugify(in); got != want {
			t.Fatalf("slugify(%q) = %q, want %q", in, got, want)
		}
	}
}
