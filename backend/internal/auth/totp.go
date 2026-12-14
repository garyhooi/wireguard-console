package auth

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/hotp"
	"github.com/pquerna/otp/totp"
)

// totpPeriod and totpSkew match the enrollment parameters (GenerateTOTP) and
// the library's Validate defaults: 30 s steps, one step of clock drift each way.
const (
	totpPeriod = 30
	totpSkew   = 1
)

func GenerateTOTP() (*otp.Key, error) {
	secret, err := totp.Generate(totp.GenerateOpts{
		Issuer:      "WireGuard Console",
		AccountName: "admin",
		Period:      30,
		Digits:      otp.DigitsSix,
		Algorithm:   otp.AlgorithmSHA1,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to generate TOTP: %w", err)
	}

	return secret, nil
}

// MatchTOTPStep checks code against the time steps around now and returns
// the step (counter) it matched. Callers must persist that step and refuse any
// step <= the last one used, so a code is single-use (RFC 6238 §5.2); a bare
// boolean check would let one observed code be replayed for ~90 seconds.
func MatchTOTPStep(secret, code string, now time.Time) (int64, bool) {
	opts := hotp.ValidateOpts{Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1}
	current := now.Unix() / totpPeriod
	// Newest first, so an accepted code always consumes the latest step it
	// could stand for.
	for step := current + totpSkew; step >= current-totpSkew; step-- {
		if step < 0 {
			continue
		}
		ok, err := hotp.ValidateCustom(code, uint64(step), secret, opts)
		if err == nil && ok {
			return step, true
		}
	}
	return 0, false
}

func GenerateBackupCodes(count int) ([]string, error) {
	codes := make([]string, count)
	for i := 0; i < count; i++ {
		b := make([]byte, 5)
		if _, err := rand.Read(b); err != nil {
			return nil, fmt.Errorf("failed to generate random bytes: %w", err)
		}
		codes[i] = hex.EncodeToString(b)[:8]
	}
	return codes, nil
}
