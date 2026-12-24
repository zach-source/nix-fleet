package pki

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseValidityDuration(t *testing.T) {
	const day = 24 * time.Hour
	keep := map[string]time.Duration{
		"":        365 * day,
		"90d":     90 * day,
		"1y":      365 * day,
		"24h":     day,
		"365d":    365 * day,
		"5y":      5 * 365 * day,
		"10y":     10 * 365 * day,
		"8760h":   365 * day,
		" 90D ":   90 * day,
		"+90d":    90 * day,
		"106751d": 106751 * day,
		"292y":    292 * 365 * day,
	}
	for in, want := range keep {
		got, err := ParseValidityDuration(in)
		if err != nil || got != want {
			t.Errorf("%q = %v, %v; want %v", in, got, err, want)
		}
	}

	refuse := []string{
		// Trailing or mixed text.
		"12abcd", "1x5y", "1.5d", "90 d", "12h30d", "1y30d", "1_0d", "0x10d", "d", "y", "90", "   ",
		// Zero or negative.
		"0d", "-1d", "0y", "-1y", "0", "0h", "-24h",
		// Overflow.
		"106752d", "293y", "1000000y", "99999999999999999999d", "9999999999h",
	}
	for _, in := range refuse {
		if got, err := ParseValidityDuration(in); err == nil || got != 0 {
			t.Errorf("%q = %v, %v; want 0 and an error", in, got, err)
		}
	}
}

func TestPKIConfigValidateRefusesBadValidity(t *testing.T) {
	load := func(t *testing.T, block string) *PKIConfig {
		t.Helper()
		path := filepath.Join(t.TempDir(), "pki.yaml")
		if err := os.WriteFile(path, []byte("recipients: [age1x]\n"+block+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadPKIConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}

	// The defaults 10y, 5y and 90d stay valid.
	if err := load(t, "intermediateCA: {}").Validate(); err != nil {
		t.Errorf("default validities: %v", err)
	}
	for _, key := range []string{"rootCA", "intermediateCA", "defaults"} {
		if err := load(t, key+": {validity: 12abcd}").Validate(); err == nil {
			t.Errorf("%s.validity 12abcd: no error", key)
		}
	}
}
