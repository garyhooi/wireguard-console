package auth

import (
	"testing"
	"time"

	"github.com/pquerna/otp/totp"
)

func TestMatchTOTPStepReturnsCounter(t *testing.T) {
	key, err := GenerateTOTP()
	if err != nil {
		t.Fatalf("GenerateTOTP: %v", err)
	}
	// Middle of a step, so ±1 step stays unambiguous.
	now := time.Unix(1_800_000_015, 0)
	wantStep := now.Unix() / totpPeriod

	for _, tc := range []struct {
		name   string
		offset time.Duration
		want   int64
	}{
		{"current step", 0, wantStep},
		{"previous step (clock drift)", -30 * time.Second, wantStep - 1},
		{"next step (clock drift)", 30 * time.Second, wantStep + 1},
	} {
		code, err := totp.GenerateCode(key.Secret(), now.Add(tc.offset))
		if err != nil {
			t.Fatalf("%s: GenerateCode: %v", tc.name, err)
		}
		step, ok := MatchTOTPStep(key.Secret(), code, now)
		if !ok {
			t.Errorf("%s: code must match", tc.name)
			continue
		}
		if step != tc.want {
			t.Errorf("%s: step = %d, want %d", tc.name, step, tc.want)
		}
	}
}

func TestMatchTOTPStepRejectsOutsideWindow(t *testing.T) {
	key, err := GenerateTOTP()
	if err != nil {
		t.Fatalf("GenerateTOTP: %v", err)
	}
	now := time.Unix(1_800_000_015, 0)
	code, err := totp.GenerateCode(key.Secret(), now.Add(-90*time.Second))
	if err != nil {
		t.Fatalf("GenerateCode: %v", err)
	}
	// Guard against the 1-in-10^6 chance the stale code collides with a
	// code in the accepted window.
	for _, d := range []time.Duration{-30 * time.Second, 0, 30 * time.Second} {
		c, _ := totp.GenerateCode(key.Secret(), now.Add(d))
		if c == code {
			t.Skip("stale code collides with an in-window code")
		}
	}
	if _, ok := MatchTOTPStep(key.Secret(), code, now); ok {
		t.Error("a code three steps old must not match")
	}
	for _, bad := range []string{"", "12345", "1234567", "abcdef"} {
		if _, ok := MatchTOTPStep(key.Secret(), bad, now); ok {
			t.Errorf("malformed code %q must not match", bad)
		}
	}
}
