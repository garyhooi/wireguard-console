package e2e

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pquerna/otp/totp"
)

const pkIPReplay = "198.51.100.20"

// TestTOTPCodeIsSingleUse: an authenticator code is accepted once. A second
// login, a step-up, or a concurrent submission with the same code is refused
// (RFC 6238 §5.2). Regression for one observed code minting several sessions
// and then also satisfying a step-up within its validity window.
//
// Codes here are generated with totp.GenerateCode directly — not the suite's
// currentTOTPCode helper, which clears the replay guard.
func TestTOTPCodeIsSingleUse(t *testing.T) {
	dbURL := pkDBURL(t)
	const email = "totp-replay@console.test"
	enrolled, secret, adminID, _ := pkSetupTOTPAdmin(t, dbURL, email)
	targetID := pkSeedAdmin(t, dbURL, "totp-replay-target@console.test", "admin")

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	defer pool.Close()

	// Enrollment consumed its own code: the step is recorded.
	var lastStep *int64
	if err := pool.QueryRow(ctx, `SELECT totp_last_used_step FROM admins WHERE id = $1`, adminID).Scan(&lastStep); err != nil {
		t.Fatalf("read totp_last_used_step: %v", err)
	}
	if nowStep := time.Now().Unix() / 30; lastStep == nil || *lastStep < nowStep-2 || *lastStep > nowStep+1 {
		t.Fatalf("totp_last_used_step after enrollment = %v, want ~%d", lastStep, nowStep)
	}

	clearGuard := func() {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE admins SET totp_last_used_step = NULL WHERE id = $1`, adminID); err != nil {
			t.Fatalf("clear replay guard: %v", err)
		}
	}
	codeNow := func() string {
		t.Helper()
		c, err := totp.GenerateCode(secret, time.Now())
		if err != nil {
			t.Fatalf("generate totp: %v", err)
		}
		return c
	}
	pendingLogin := func() *actor {
		t.Helper()
		act := newActor()
		out := pkPasswordLogin(t, act, email, pkPassword, pkIPReplay)
		if !pkBool(out, "pending_mfa") {
			t.Fatalf("login did not return pending_mfa: %v", out)
		}
		return act
	}
	submit := func(act *actor, code string) (*http.Response, map[string]interface{}) {
		return pkDo(t, act, pkIPReplay, "POST", "/api/auth/mfa/totp", "", map[string]string{"code": code})
	}

	// 1. First use of a code signs in.
	clearGuard()
	code := codeNow()
	first := pendingLogin()
	if resp, out := submit(first, code); resp.StatusCode != 200 {
		t.Fatalf("first use of code = %d %v, want 200", resp.StatusCode, out)
	}

	// 2. The same code cannot mint a second session.
	second := pendingLogin()
	if resp, out := submit(second, code); resp.StatusCode == 200 || pkCode(out) != "mfa_invalid" {
		t.Fatalf("replayed login code = %d %v, want rejection with mfa_invalid", resp.StatusCode, out)
	}
	if _, ok := second.jar["wgc_session"]; ok {
		t.Fatal("replayed login code minted a session")
	}

	// 3. ...nor satisfy a step-up on an existing session.
	stepUp := func(c string) (*http.Response, map[string]interface{}) {
		return pkDo(t, enrolled, pkIPReplay, "POST", "/api/admins/"+targetID+"/reset-password", enrolled.csrf, map[string]string{"code": c})
	}
	if resp, out := stepUp(code); resp.StatusCode != 401 || pkCode(out) != "mfa_invalid" {
		t.Fatalf("replayed step-up code = %d %v, want 401 mfa_invalid", resp.StatusCode, out)
	}
	// Control: the very same code passes once the guard is cleared, so the
	// refusal above was the replay guard and nothing else.
	clearGuard()
	if resp, out := stepUp(code); resp.StatusCode != 200 {
		t.Fatalf("step-up with unused code = %d %v, want 200", resp.StatusCode, out)
	}

	// 4. Concurrent submissions of one code: exactly one session.
	clearGuard()
	const racers = 6
	actors := make([]*actor, racers)
	for i := range actors {
		actors[i] = pendingLogin()
	}
	raceCode := codeNow()
	statuses := make([]int, racers)
	var wg sync.WaitGroup
	for i, act := range actors {
		wg.Add(1)
		go func(i int, act *actor) {
			defer wg.Done()
			// Own source IP per racer: the losers' failures must not trip
			// the shared per-IP lockout for the others.
			ip := "198.51.100." + strconv.Itoa(30+i)
			resp, _ := pkDo(t, act, ip, "POST", "/api/auth/mfa/totp", "", map[string]string{"code": raceCode})
			statuses[i] = resp.StatusCode
		}(i, act)
	}
	wg.Wait()
	ok := 0
	for _, s := range statuses {
		if s == 200 {
			ok++
		}
	}
	if ok != 1 {
		t.Fatalf("concurrent submissions of one code: statuses %v, want exactly one 200", statuses)
	}
}
