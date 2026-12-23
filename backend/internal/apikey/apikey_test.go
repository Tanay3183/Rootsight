package apikey

import "testing"

func TestGenerateParseVerify(t *testing.T) {
	raw, prefix, hash, err := Generate("pepper-1")
	if err != nil {
		t.Fatalf("generate failed: %v", err)
	}
	gotPrefix, err := ParsePrefix(raw)
	if err != nil || gotPrefix != prefix {
		t.Fatalf("expected prefix %q, got %q (err=%v)", prefix, gotPrefix, err)
	}
	if !Verify(hash, raw, "pepper-1") {
		t.Fatal("expected valid key to verify")
	}
	if Verify(hash, raw, "pepper-2") {
		t.Fatal("expected different pepper to fail")
	}
	if Verify(hash, raw+"x", "pepper-1") {
		t.Fatal("expected modified key to fail")
	}
}

func TestParsePrefixRejectsInvalid(t *testing.T) {
	for _, bad := range []string{"", "rs_short_secret", "xx_0123456789ab_0123456789abcdef0123456789abcdef0123456789abcdef"} {
		if _, err := ParsePrefix(bad); err == nil {
			t.Fatalf("expected %q to be rejected", bad)
		}
	}
}
