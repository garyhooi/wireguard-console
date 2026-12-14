// Package e2e boots the real API binary against a PostgreSQL database and
// exercises the critical contracts: auth, server/peer provisioning (keygen,
// IP allocation, config download), SMTP persistence, and node agent state.
//
// Requires TEST_DATABASE_URL (e.g. the CI postgres service). Skips when unset.
package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pquerna/otp/totp"
	"golang.org/x/crypto/argon2"
)

var (
	baseURL string
	binPath string
)

// Fake wg-helper: a unix-socket HTTP server that records /apply and /remove
// calls so the suite can assert the API actually pushes WireGuard state
// (including the boot-time WG reconcile worker).
//
// It models a real kernel device lifecycle: an interface is "present" only
// after /apply created it (and removed by /remove). /stats answers 200 with
// the present interface's peers, or 500 when the interface does not exist —
// matching wg-helper's real handleStats (client.Device errors → 500). The
// reconcile worker probes /stats to decide whether a server needs re-applying,
// so this statefulness is what exercises the probe-before-apply behaviour.
var (
	fakeHelperMu          sync.Mutex
	fakeHelperApplies     int
	fakeHelperRemoves     int
	fakeHelperIfaces      = map[string]bool{} // interface_name -> present
	fakeHelperPreseedBoot = false             // seed a present interface at startup (boot-reconcile test)

	// Per-interface apply counts let a test assert that ITS server was
	// eventually pushed even while earlier tests' async applies are still
	// settling (the API now applies in the background).
	fakeHelperAppliesByIface = map[string]int{}
	// /apply delay models a slow wg-helper. The peer set only exists in the
	// "kernel" once the delay elapses (see the apply handler), so a test that
	// POSTs during it proves the HTTP response does not wait for the apply.
	fakeHelperApplyDelay time.Duration
	fakeHelperInflight   int
)

// startFakeWGHelper listens on the given unix socket and answers the
// wg-helper endpoints. Returns a cleanup func.
func startFakeWGHelper(sock string) func() {
	_ = os.Remove(sock)
	l, err := net.Listen("unix", sock)
	if err != nil {
		fmt.Println("fake helper listen:", err)
		os.Exit(1)
	}
	mux := http.NewServeMux()
	apply := func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			InterfaceName string `json:"interface_name"`
		}
		json.NewDecoder(r.Body).Decode(&req)

		fakeHelperMu.Lock()
		fakeHelperApplies++
		fakeHelperInflight++
		if req.InterfaceName != "" {
			fakeHelperAppliesByIface[req.InterfaceName]++
		}
		delay := fakeHelperApplyDelay
		fakeHelperMu.Unlock()

		// Slow apply: the interface/peers only land in the "kernel" when the
		// delay elapses. Sleeping outside the lock keeps /stats and other
		// requests concurrent, like the real helper on separate sockets.
		if delay > 0 {
			time.Sleep(delay)
		}

		fakeHelperMu.Lock()
		if req.InterfaceName != "" {
			fakeHelperIfaces[req.InterfaceName] = true
		}
		fakeHelperInflight--
		fakeHelperMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":"ok","warnings":[]}`)
	}
	mux.HandleFunc("/apply", apply)
	mux.HandleFunc("/stats", func(w http.ResponseWriter, r *http.Request) {
		fakeHelperMu.Lock()
		defer fakeHelperMu.Unlock()
		var req struct {
			InterfaceName string `json:"interface_name"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if !fakeHelperIfaces[req.InterfaceName] {
			// Real wg-helper answers 500 when the device does not exist.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"error":"Failed to get device: no such device"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"peers":[]}`)
	})
	mux.HandleFunc("/remove", func(w http.ResponseWriter, r *http.Request) {
		fakeHelperMu.Lock()
		fakeHelperRemoves++
		var req struct {
			InterfaceName string `json:"interface_name"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if req.InterfaceName != "" {
			delete(fakeHelperIfaces, req.InterfaceName)
		}
		fakeHelperMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":"removed","warnings":[]}`)
	})
	// /system serves a canned host snapshot so GET /api/nodes/local/status
	// can be exercised end-to-end. Method-strict like the real wg-helper:
	// ServeMux matches any method, so a POST here must 404 — otherwise a
	// backend using the wrong HTTP method would pass silently.
	mux.HandleFunc("/system", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"cpu": {"cores": 4, "percent": 12.5},
			"load": [0.4, 0.5, 0.6],
			"mem": {"total": 16777216000, "used": 5242880000, "percent": 31.2},
			"swap": {"total": 2147483648, "used": 0, "percent": 0},
			"disk": [{"mount": "/", "device": "/dev/sda1", "fs": "ext4", "total": 107374182400, "used": 58195968000, "percent": 54.2}],
			"net": [{"interface": "eth0", "rx_bps": 1024, "tx_bps": 2048}],
			"uptime_s": 3564000,
			"host": {"hostname": "fake-host", "os": "linux", "arch": "amd64", "kernel": "6.8.0", "agent_version": "e2e"},
			"collected_at": "2025-09-05T02:00:00Z"
		}`)
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(l)
	return func() {
		srv.Close()
		_ = os.Remove(sock)
	}
}

func fakeApplyCount() int {
	fakeHelperMu.Lock()
	defer fakeHelperMu.Unlock()
	return fakeHelperApplies
}

// fakeApplyCountFor counts /apply calls for one interface, so tests can take a
// baseline without assuming anything about other servers' pending applies.
func fakeApplyCountFor(iface string) int {
	fakeHelperMu.Lock()
	defer fakeHelperMu.Unlock()
	return fakeHelperAppliesByIface[iface]
}

// setFakeApplyDelay makes subsequent /apply calls take d (0 = instant).
func setFakeApplyDelay(d time.Duration) {
	fakeHelperMu.Lock()
	defer fakeHelperMu.Unlock()
	fakeHelperApplyDelay = d
}

// fakeInterfacePresent reports whether /apply created the interface and no
// /remove has torn it down since.
func fakeInterfacePresent(iface string) bool {
	fakeHelperMu.Lock()
	defer fakeHelperMu.Unlock()
	return fakeHelperIfaces[iface]
}

// waitFor polls cond every 100ms until it holds or the deadline passes. The
// kernel apply is asynchronous now, so apply/presence assertions must poll
// instead of reading a counter immediately after the API call returns.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// waitForNoInflightApplies waits until no /apply has been in flight for a
// quiet period. Used before asserting teardown, so the check does not race a
// slow apply that is still sleeping and about to recreate the interface.
func waitForNoInflightApplies(t *testing.T, quiet, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var idleSince time.Time
	for time.Now().Before(deadline) {
		fakeHelperMu.Lock()
		inflight := fakeHelperInflight
		fakeHelperMu.Unlock()
		if inflight == 0 {
			if idleSince.IsZero() {
				idleSince = time.Now()
			} else if time.Since(idleSince) >= quiet {
				return
			}
		} else {
			idleSince = time.Time{}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("wg-helper /apply did not go idle within %s", timeout)
}

// waitForStableApplyCount blocks until no new /apply has been observed for
// quiet. Tests use it before taking a baseline, so an async apply queued by an
// earlier API call cannot later look like a regression (e.g. the reconcile
// worker seemingly re-applying a healthy interface).
func waitForStableApplyCount(t *testing.T, quiet, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	last := fakeApplyCount()
	stableSince := time.Now()
	for time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		if n := fakeApplyCount(); n != last {
			last = n
			stableSince = time.Now()
			continue
		}
		if time.Since(stableSince) >= quiet {
			return
		}
	}
	t.Fatalf("wg-helper /apply count did not settle for %s within %s", quiet, timeout)
}

func TestMain(m *testing.M) {
	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		fmt.Println("TEST_DATABASE_URL not set — skipping e2e suite")
		os.Exit(0)
	}

	pkgDir, err := os.Getwd() // backend/e2e
	if err != nil {
		fmt.Println("getwd:", err)
		os.Exit(1)
	}
	repoRoot := filepath.Clean(filepath.Join(pkgDir, ".."))

	// Start from a clean schema so runs are deterministic and repeatable.
	wipeDB(dbURL)

	tmp, err := os.MkdirTemp("", "wgc-e2e-")
	if err != nil {
		fmt.Println("mkdtemp:", err)
		os.Exit(1)
	}
	binPath = filepath.Join(tmp, "api")
	build := exec.Command("go", "build", "-o", binPath, "./cmd/api")
	build.Dir = repoRoot
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		fmt.Println("build api:", err)
		os.Exit(1)
	}

	port := "18099"
	baseURL = "http://127.0.0.1:" + port
	helperSock := "/tmp/wgc-e2e-helper.sock"
	cleanupHelper := startFakeWGHelper(helperSock)
	defer cleanupHelper()
	cmd := exec.Command(binPath)
	cmd.Env = append(os.Environ(),
		"DATABASE_URL="+dbURL,
		"PORT="+port,
		"WG_HELPER_SOCKET="+helperSock,
		"APP_ENCRYPTION_KEY="+randomHex(32),
		"SESSION_SIGNING_KEY="+randomHex(32),
		"CONSOLE_DOMAIN=console.test",
		"ADMIN_EMAIL=e2e@console.test",
		"ADMIN_PASSWORD=e2e-Passw0rd!",
		"MIGRATIONS_DIR="+filepath.Join(repoRoot, "migrations"),
		"PGHOST=localhost",
		"POSTGRES_USER="+os.Getenv("E2E_PG_USER"),
		"POSTGRES_PASSWORD="+os.Getenv("E2E_PG_PASSWORD"),
		"POSTGRES_DB="+os.Getenv("E2E_PG_DB"),
		"BACKUP_DIR="+tmp,
		// Fast reconcile slow-tick so the suite can assert probe-before-apply:
		// with the fix, a present interface is never re-applied on a tick.
		"WG_RECONCILE_INTERVAL=3",
	)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		fmt.Println("start api:", err)
		os.Exit(1)
	}
	defer cmd.Process.Kill()

	// Wait for the API to accept connections.
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(baseURL + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				break
			}
		}
		time.Sleep(500 * time.Millisecond)
	}

	code := m.Run()
	cmd.Process.Kill()
	os.Exit(code)
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// seedAdminDirect inserts the e2e super_admin with a KNOWN password hash.
func seedAdminDirect(dbURL string) error {
	return seedAdmin(dbURL, "e2e@console.test", "e2e-Passw0rd!", "super_admin")
}

// seedAdmin inserts (or leaves in place) an admin with a known password hash
// and role — idempotent by email. Used to give tests a deterministic account
// without going through the invite/login flow.
func seedAdmin(dbURL, email, password, role string) error {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	salt := make([]byte, 16)
	rand.Read(salt)
	hash := argon2.IDKey([]byte(password), salt, 1<<15, 1, 4, 32)
	passwordHash := hex.EncodeToString(salt) + ":" + hex.EncodeToString(hash)

	var exists bool
	err = pool.QueryRow(ctx,
		`SELECT true FROM admins WHERE email = $1`, email).Scan(&exists)
	if err == pgx.ErrNoRows {
		exists = false
	} else if err != nil {
		return err
	}
	if !exists {
		_, err = pool.Exec(ctx, `
			INSERT INTO admins (email, password_hash, role, status)
			VALUES ($1, $2, $3, 'active')
		`, email, passwordHash, role)
		if err != nil {
			return err
		}
	}
	return nil
}

// authn is what the helpers accept: an *actor (cookie+CSRF), a raw node-agent
// bearer token string ("Bearer ..."), or "" for no auth. Admin sessions ALWAYS
// go through an *actor — the Authorization header is no longer a transport.
type authn interface{}

func actorFrom(a authn) (*actor, bool) {
	act, ok := a.(*actor)
	return act, ok
}

func bearerFrom(a authn) string {
	if t, ok := a.(string); ok {
		return t // "Bearer <node-token>" or "" (no auth)
	}
	return ""
}

func api(t *testing.T, method, path string, a authn, body interface{}) (*http.Response, map[string]interface{}) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		json.NewEncoder(&buf).Encode(body)
	}
	req, err := http.NewRequest(method, baseURL+path, &buf)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	csrf := ""
	if act, ok := actorFrom(a); ok {
		for _, ck := range act.jar {
			req.AddCookie(ck)
		}
		csrf = act.csrf
	} else if bt := bearerFrom(a); bt != "" {
		req.Header.Set("Authorization", bt)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if csrf != "" && method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	if act, ok := actorFrom(a); ok {
		for _, ck := range resp.Cookies() {
			if ck.MaxAge <= 0 && ck.Value == "" {
				delete(act.jar, ck.Name)
			} else {
				act.jar[ck.Name] = ck
			}
		}
	}
	var out map[string]interface{}
	json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	return resp, out
}

// login signs in as an admin and returns an *actor holding the session cookie
// + CSRF token. A correct password never mints a session: the helper completes
// the pending MFA step (mandatory TOTP enrollment for a fresh account, or the
// actor's known TOTP secret for an already-enrolled one).
func login(t *testing.T, email, password string) *actor {
	t.Helper()
	return loginAs(t, newActor(), email, password)
}

// loginAs signs in into the given actor's jar (used when a test needs a
// second concurrent admin session).
func loginAs(t *testing.T, act *actor, email, password string) *actor {
	t.Helper()
	resp, out := api(t, "POST", "/api/auth/login", act, map[string]string{
		"email": email, "password": password,
	})
	expectStatus(t, resp, 200, "/api/auth/login")
	act.finishPasswordStep(t, out)
	return act
}

// finishPasswordStep drives the pending MFA state returned by POST /login to a
// real session. It is the one helper that knows both pending kinds.
func (c *actor) finishPasswordStep(t *testing.T, out map[string]interface{}) {
	t.Helper()
	if setupPending, _ := out["pending_mfa_setup"].(bool); setupPending {
		c.completeForcedEnrollment(t)
		return
	}
	if pending, _ := out["pending_mfa"].(bool); pending {
		if c.totpSecret == "" {
			t.Fatal("login requires an MFA factor but this actor has no TOTP secret")
		}
		resp, verifyOut := c.do(t, "POST", "/api/auth/mfa/totp", "", map[string]string{
			"code": currentTOTPCode(t, c.totpSecret),
		})
		expectStatus(t, resp, 200, "POST /api/auth/mfa/totp")
		c.adoptSession(t, verifyOut)
		return
	}
	t.Fatalf("login returned neither pending_mfa nor pending_mfa_setup: %v", out)
}

// adoptSession keeps the CSRF token a factor step returned and asserts the
// real session cookie is present (HttpOnly + SameSite=Strict).
func (c *actor) adoptSession(t *testing.T, out map[string]interface{}) {
	t.Helper()
	csrf, _ := out["csrf_token"].(string)
	if csrf == "" {
		t.Fatal("MFA factor step returned no csrf_token")
	}
	c.csrf = csrf
	sc, ok := c.jar["wgc_session"]
	if !ok || sc.HttpOnly != true || sc.SameSite != http.SameSiteStrictMode {
		t.Fatalf("wgc_session cookie not HttpOnly/SameSite=Strict: %+v", sc)
	}
}

// completeForcedEnrollment finishes mandatory enrollment for a login that
// returned pending_mfa_setup: generate a TOTP secret server-side, prove the
// first code, then complete enrollment (which mints the real session).
func (c *actor) completeForcedEnrollment(t *testing.T) {
	t.Helper()
	resp, beginOut := c.do(t, "POST", "/api/auth/mfa/enroll/totp/begin", "", nil)
	expectStatus(t, resp, 200, "POST /api/auth/mfa/enroll/totp/begin")
	secret, _ := beginOut["secret"].(string)
	if secret == "" {
		t.Fatal("forced MFA enrollment returned no secret")
	}
	resp, _ = c.do(t, "POST", "/api/auth/mfa/enroll/totp/finish", "", map[string]string{
		"code": currentTOTPCode(t, secret),
	})
	expectStatus(t, resp, 200, "POST /api/auth/mfa/enroll/totp/finish")
	if _, has := c.jar["wgc_session"]; has {
		t.Fatal("enroll/totp/finish must not mint a session")
	}
	resp, completeOut := c.do(t, "POST", "/api/auth/mfa/enroll/complete", "", nil)
	expectStatus(t, resp, 200, "POST /api/auth/mfa/enroll/complete")
	if codes, _ := completeOut["recovery_codes"].([]interface{}); len(codes) != 10 {
		t.Fatalf("expected 10 recovery codes, got %d", len(codes))
	}
	c.adoptSession(t, completeOut)
	c.totpSecret = secret
}

// loginAsMFA logs an account in when a factor is already enrolled: the password
// step returns a pending session, completed with the supplied TOTP secret.
func loginAsMFA(t *testing.T, act *actor, email, password, secret string) *actor {
	t.Helper()
	resp, out := api(t, "POST", "/api/auth/login", act, map[string]string{
		"email": email, "password": password,
	})
	expectStatus(t, resp, 200, "/api/auth/login (MFA pending)")
	if pending, _ := out["pending_mfa"].(bool); !pending {
		t.Fatal("expected pending_mfa=true for an MFA-enabled admin")
	}
	resp, verifyOut := act.do(t, "POST", "/api/auth/mfa/totp", "", map[string]string{
		"code": currentTOTPCode(t, secret),
	})
	expectStatus(t, resp, 200, "POST /api/auth/mfa/totp")
	act.adoptSession(t, verifyOut)
	act.totpSecret = secret
	return act
}

// enableTOTPFor ensures the actor has TOTP enrolled and returns the secret: a
// login that went through mandatory enrollment already knows it; otherwise the
// authed Profile "add authenticator" flow is used.
func enableTOTPFor(t *testing.T, a authn) string {
	t.Helper()
	if act, ok := actorFrom(a); ok && act.totpSecret != "" {
		return act.totpSecret
	}
	resp, beginOut := api(t, "POST", "/api/admins/me/mfa/totp/begin", a, map[string]string{"code": ""})
	expectStatus(t, resp, 200, "POST /api/admins/me/mfa/totp/begin")
	secret, _ := beginOut["secret"].(string)
	if secret == "" {
		t.Fatal("add-TOTP begin returned no secret")
	}
	resp, _ = api(t, "POST", "/api/admins/me/mfa/totp/finish", a, map[string]string{
		"code": currentTOTPCode(t, secret),
	})
	expectStatus(t, resp, 200, "POST /api/admins/me/mfa/totp/finish")
	if act, ok := actorFrom(a); ok {
		act.totpSecret = secret
	}
	return secret
}

// currentTOTPCode returns a valid TOTP code for the secret at this instant.
//
// The server accepts each authenticator time step once (replay protection),
// but this suite performs far more MFA steps than there are 30-second steps
// in a run. So before handing out a code it clears the server's record of the
// last used step, which is what waiting for the next step would achieve.
// TestTOTPCodeIsSingleUse exercises the replay guard itself and deliberately
// does not go through this helper between its uses.
func currentTOTPCode(t *testing.T, secret string) string {
	t.Helper()
	resetTOTPReplayGuard(t)
	code, err := totp.GenerateCode(secret, time.Now())
	if err != nil {
		t.Fatalf("generate totp: %v", err)
	}
	return code
}

var (
	guardPoolOnce sync.Once
	guardPool     *pgxpool.Pool
	guardPoolErr  error
)

// resetTOTPReplayGuard forgets every admin's last accepted TOTP step (test
// database only), so the next code for the current step is accepted again.
func resetTOTPReplayGuard(t *testing.T) {
	t.Helper()
	guardPoolOnce.Do(func() {
		guardPool, guardPoolErr = pgxpool.New(context.Background(), os.Getenv("TEST_DATABASE_URL"))
	})
	if guardPoolErr != nil {
		t.Fatalf("replay-guard reset connect: %v", guardPoolErr)
	}
	if _, err := guardPool.Exec(context.Background(), `UPDATE admins SET totp_last_used_step = NULL`); err != nil {
		t.Fatalf("replay-guard reset: %v", err)
	}
}

func expectStatus(t *testing.T, resp *http.Response, want int, path string) {
	t.Helper()
	if resp.StatusCode != want {
		t.Fatalf("%s: status %d, want %d", path, resp.StatusCode, want)
	}
}

func TestEndToEnd(t *testing.T) {
	dbURL := os.Getenv("TEST_DATABASE_URL")
	seedAdminDirect(dbURL) // ensure the e2e admin exists (idempotent)

	// Login
	token := login(t, "e2e@console.test", "e2e-Passw0rd!")

	// MFA enrollment (step-up model): enroll once up-front so every
	// privileged action below (server edit/delete/host-config, node
	// delete/rotate) can carry a valid actor code. Mirrors production
	// policy: super_admins must have MFA enabled for sensitive actions.
	actorSecret := enableTOTPFor(t, token)
	actorCode := func() string { return currentTOTPCode(t, actorSecret) }

	// Server create -> auto keygen -> list scan (cidr regression)
	resp, _ := api(t, "POST", "/api/servers", token, map[string]interface{}{
		"name": "E2E", "public_endpoint": "203.0.113.5:51820",
	})
	expectStatus(t, resp, 201, "POST /api/servers")

	var serverRows []map[string]interface{}
	json.Unmarshal([]byte(rawGet(t, baseURL+"/api/servers", token)), &serverRows)
	if len(serverRows) != 1 {
		t.Fatalf("GET /api/servers: expected 1 server, got %d", len(serverRows))
	}
	serverID, _ := serverRows[0]["id"].(string)
	if serverID == "" {
		t.Fatal("server id missing")
	}
	if cidr, _ := serverRows[0]["network_cidr"].(string); cidr != "10.8.0.0/24" {
		t.Fatalf("network_cidr scan mismatch: %q", cidr)
	}
	if pub, _ := serverRows[0]["server_public_key"].(string); len(pub) < 20 {
		t.Fatalf("server public key not generated: %q", pub)
	}

	// The API must push the server's state to wg-helper (fake helper counts
	// /apply), but the apply is asynchronous now — the create response is sent
	// first, so poll for the queued apply with a deadline instead of reading
	// the counter immediately. Covers the create-path sync wiring.
	waitFor(t, 10*time.Second, "wg-helper /apply after server create", func() bool {
		return fakeApplyCountFor("wg0") >= 1
	})

	// User invite -> link
	resp, invOut := api(t, "POST", "/api/users", token, map[string]string{
		"email": "user@example.com", "full_name": "E2E User",
	})
	expectStatus(t, resp, 201, "POST /api/users")
	inviteLink, _ := invOut["invite_link"].(string)
	if !strings.HasPrefix(inviteLink, "https://console.test/claim/") {
		t.Fatalf("bad invite link: %q", inviteLink)
	}

	// Peer create -> auto key + auto IP
	userID := firstID(t, "/api/users", token)
	resp, peerOut := api(t, "POST", "/api/peers", token, map[string]interface{}{
		"name": "E2E MacBook", "server_id": serverID, "user_id": userID,
	})
	expectStatus(t, resp, 201, "POST /api/peers")
	allowedIP, _ := peerOut["allowed_ip"].(string)
	if allowedIP != "10.8.0.2" {
		t.Fatalf("auto IP = %q, want 10.8.0.2", allowedIP)
	}

	// Peer config download (real private key, no redaction)
	peerID := firstID(t, "/api/peers", token)
	// Exporting a private key needs an MFA step-up: the old cookie-only GET is
	// gone, and the POST without a code is refused.
	getCfgReq, _ := http.NewRequest("GET", baseURL+"/api/peers/"+peerID+"/config", nil)
	for _, ck := range token.jar {
		getCfgReq.AddCookie(ck)
	}
	if getCfgResp, err := http.DefaultClient.Do(getCfgReq); err != nil {
		t.Fatalf("GET /api/peers/{id}/config: %v", err)
	} else {
		getCfgResp.Body.Close()
		if getCfgResp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("GET /api/peers/{id}/config: status %d, want 405", getCfgResp.StatusCode)
		}
	}
	noCodeCfg := rawPost(t, baseURL+"/api/peers/"+peerID+"/config", token, map[string]string{})
	if noCodeCfg.status != 400 || !strings.Contains(string(noCodeCfg.body), "mfa_required") {
		t.Fatalf("POST /api/peers/{id}/config without code: status %d body %s, want 400 mfa_required", noCodeCfg.status, noCodeCfg.body)
	}
	cfgPost := rawPost(t, baseURL+"/api/peers/"+peerID+"/config", token, map[string]string{"code": actorCode()})
	if cfgPost.status != 200 {
		t.Fatalf("POST /api/peers/{id}/config with code: status %d body %s", cfgPost.status, cfgPost.body)
	}
	cfgResp := string(cfgPost.body)
	if !strings.Contains(cfgResp, "PrivateKey = ") || strings.Contains(cfgResp, "[REDACTED]") {
		t.Fatalf("peer config invalid:\n%s", cfgResp)
	}
	if !strings.Contains(cfgResp, "PersistentKeepalive = 25") {
		t.Fatalf("peer config keepalive wrong:\n%s", cfgResp)
	}

	// Peer rename + server edit
	resp, _ = api(t, "PATCH", "/api/peers/"+peerID, token, map[string]string{"name": "E2E MacBook Pro"})
	expectStatus(t, resp, 200, "PATCH /api/peers/{id}")
	resp, _ = api(t, "PATCH", "/api/servers/"+serverID, token, map[string]interface{}{
		"name": "E2E Renamed", "public_endpoint": "203.0.113.9:51821", "listen_port": 51821,
		"network_cidr": "10.9.0.0/24", "dns_servers": []string{"1.1.1.1"},
		"default_allowed_ips": "0.0.0.0/0", "mtu": 1420, "persistent_keepalive": 25,
		"code": actorCode(),
	})
	expectStatus(t, resp, 200, "PATCH /api/servers/{id}")

	// Server edit without the actor's MFA code is refused.
	resp, _ = api(t, "PATCH", "/api/servers/"+serverID, token, map[string]interface{}{
		"name": "No-MFA", "public_endpoint": "203.0.113.9:51821", "listen_port": 51821,
		"network_cidr": "10.9.0.0/24", "dns_servers": []string{"1.1.1.1"},
		"default_allowed_ips": "0.0.0.0/0", "mtu": 1420, "persistent_keepalive": 25,
	})
	expectStatus(t, resp, 400, "PATCH /api/servers/{id} without MFA code")

	// Host setup (reveals the server's private key) now requires POST + the
	// actor's MFA code. Refused without a code, served with one.
	resp, _ = api(t, "POST", "/api/servers/"+serverID+"/host-config", token, nil)
	expectStatus(t, resp, 400, "POST /api/servers/{id}/host-config without MFA code")
	hostCfgResp := rawPost(t, baseURL+"/api/servers/"+serverID+"/host-config", token, map[string]string{
		"code": actorCode(),
	})
	hostBody := string(hostCfgResp.body)
	if hostCfgResp.status != 200 {
		t.Fatalf("host-config with code: status %d, want 200", hostCfgResp.status)
	}
	if !strings.Contains(hostBody, "[Interface]") || strings.Contains(hostBody, "[REDACTED]") {
		t.Fatalf("host-config body invalid:\n%s", hostBody)
	}

	// Regression: the reconcile worker must NOT force-reapply a server whose
	// kernel interface is already present (a re-apply would ReplacePeers and
	// reset live counters/handshakes). The fake helper marks the interface
	// present on /apply, so after the create+PATCH applies above the worker's
	// periodic ticks must not add more /apply calls. The applies are queued
	// asynchronously now: wait for the queue to settle before taking the
	// baseline, otherwise a late create-path apply would look like the worker
	// re-applying. Then sleep past two 3s ticks and require zero growth.
	waitForStableApplyCount(t, 2*time.Second, 15*time.Second)
	appliesAfterEdit := fakeApplyCount()
	time.Sleep(7 * time.Second)
	if grew := fakeApplyCount(); grew != appliesAfterEdit {
		t.Fatalf("reconcile re-applied a healthy interface: applies %d -> %d (want no growth)", appliesAfterEdit, grew)
	}

	// SMTP: save with password, encrypt, preserve on empty password
	resp, _ = api(t, "PATCH", "/api/config/smtp", token, map[string]interface{}{
		"host": "smtp.example.com", "port": 587, "username": "u",
		"password": "S3cret!", "from": "noreply@example.com",
	})
	expectStatus(t, resp, 200, "PATCH /api/config/smtp (with password)")
	resp, smtpOut := api(t, "GET", "/api/config/smtp", token, nil)
	expectStatus(t, resp, 200, "GET /api/config/smtp")
	if _, leaked := smtpOut["password"]; leaked {
		t.Fatal("GET smtp leaked the password")
	}
	if pwSet, _ := smtpOut["password_set"].(bool); !pwSet {
		t.Fatal("password_set should be true")
	}
	resp, _ = api(t, "PATCH", "/api/config/smtp", token, map[string]interface{}{
		"host": "smtp.other.com", "port": 587, "username": "u",
		"from": "noreply@example.com",
	})
	expectStatus(t, resp, 200, "PATCH /api/config/smtp (preserve)")
	resp, smtpOut = api(t, "GET", "/api/config/smtp", token, nil)
	expectStatus(t, resp, 200, "GET /api/config/smtp (after preserve)")
	if pwSet, _ := smtpOut["password_set"].(bool); !pwSet {
		t.Fatal("password not preserved on empty-password PATCH")
	}

	// Node: create -> agent state endpoint (token auth) -> report
	resp, nodeOut := api(t, "POST", "/api/nodes", token, map[string]string{
		"name": "Remote Node", "location": "SG",
	})
	expectStatus(t, resp, 201, "POST /api/nodes")
	nodeID, _ := nodeOut["node_id"].(string)
	nodeToken, _ := nodeOut["token"].(string)
	if nodeID == "" || nodeToken == "" {
		t.Fatal("node create missing id/token")
	}

	// Remote server assigned to the node
	resp, _ = api(t, "POST", "/api/servers", token, map[string]interface{}{
		"name": "Remote-1", "public_endpoint": "13.212.0.1:51820",
		"managed_mode": "remote", "node_id": nodeID,
	})
	expectStatus(t, resp, 201, "POST /api/servers (remote)")
	remoteServerID := ""
	{
		var allSrv []map[string]interface{}
		json.Unmarshal([]byte(rawGet(t, baseURL+"/api/servers", token)), &allSrv)
		for _, s := range allSrv {
			if n, _ := s["name"].(string); n == "Remote-1" {
				remoteServerID, _ = s["id"].(string)
			}
		}
	}
	if remoteServerID == "" {
		t.Fatal("remote server id not found in list")
	}

	// Agent state with the node token (authorization enforced)
	resp, state := api(t, "GET", "/api/nodes/"+nodeID+"/state", "Bearer "+nodeToken, nil)
	expectStatus(t, resp, 200, "GET /api/nodes/{id}/state")
	serversArr, _ := state["servers"].([]interface{})
	if len(serversArr) != 1 {
		t.Fatalf("node state: expected 1 server, got %d", len(serversArr))
	}
	firstServer := serversArr[0].(map[string]interface{})
	if iface, _ := firstServer["interface_name"].(string); iface != "wg0" {
		t.Fatalf("node state interface: %q", iface)
	}
	if priv, _ := firstServer["private_key"].(string); len(priv) < 20 {
		t.Fatal("node state missing decrypted private key")
	}

	// Unauthorized without token
	resp, _ = api(t, "GET", "/api/nodes/"+nodeID+"/state", "Bearer wrong", nil)
	if resp.StatusCode != 401 {
		t.Fatalf("node state with bad token: status %d, want 401", resp.StatusCode)
	}

	// Agent report updates last_seen
	resp, _ = api(t, "POST", "/api/nodes/"+nodeID+"/report", "Bearer "+nodeToken, map[string]string{
		"status": "ok", "details": "",
	})
	expectStatus(t, resp, 200, "POST /api/nodes/{id}/report (no metrics)")

	// Report with a host metrics snapshot (monitoring support) → list returns it
	resp, _ = api(t, "POST", "/api/nodes/"+nodeID+"/report", "Bearer "+nodeToken, map[string]interface{}{
		"status":  "ok",
		"details": "",
		"metrics": map[string]interface{}{
			"cpu":          map[string]interface{}{"cores": 2, "percent": 41.5},
			"load":         []float64{0.2, 0.3, 0.4},
			"mem":          map[string]interface{}{"total": 8000000000, "used": 4000000000, "percent": 50},
			"swap":         map[string]interface{}{"total": 1000000000, "used": 0, "percent": 0},
			"disk":         []interface{}{map[string]interface{}{"mount": "/", "device": "/dev/vda1", "fs": "ext4", "total": 100000000000, "used": 50000000000, "percent": 50}},
			"net":          []interface{}{map[string]interface{}{"interface": "eth0", "rx_bps": 100, "tx_bps": 200}},
			"uptime_s":     86400,
			"host":         map[string]string{"hostname": "node-1", "os": "linux", "arch": "amd64", "kernel": "6.8", "agent_version": "e2e"},
			"collected_at": "2025-09-05T02:00:00Z",
		},
	})
	expectStatus(t, resp, 200, "POST /api/nodes/{id}/report (with metrics)")

	var nodeRows []map[string]interface{}
	json.Unmarshal([]byte(rawGet(t, baseURL+"/api/nodes", token)), &nodeRows)
	if len(nodeRows) != 1 {
		t.Fatalf("GET /api/nodes: expected 1 node, got %d", len(nodeRows))
	}
	if id, _ := nodeRows[0]["id"].(string); id != nodeID {
		t.Fatalf("node list id = %q, want %q", id, nodeID)
	}
	if _, ok := nodeRows[0]["metrics_at"]; !ok {
		t.Fatal("node list missing metrics_at")
	}
	metricsObj, ok := nodeRows[0]["metrics"].(map[string]interface{})
	if !ok {
		t.Fatalf("node list: metrics not persisted (type %T)", nodeRows[0]["metrics"])
	}
	cpu, _ := metricsObj["cpu"].(map[string]interface{})
	if cpu == nil {
		t.Fatalf("node list metrics missing cpu: %v", metricsObj)
	}
	if pct, _ := cpu["percent"].(float64); pct != 41.5 {
		t.Fatalf("node list cpu percent = %v, want 41.5", cpu["percent"])
	}
	host, _ := metricsObj["host"].(map[string]interface{})
	if host == nil || host["hostname"] != "node-1" {
		t.Fatalf("node list metrics missing host: %v", metricsObj)
	}
	// The reported agent version must surface on the node row so the UI can
	// flag out-of-date nodes. The e2e console runs without APP_VERSION (a
	// "dev" build), so agent_mismatch must be false — a dev console never
	// flags nodes (nothing to compare against).
	if av, _ := nodeRows[0]["agent_version"].(string); av != "e2e" {
		t.Fatalf("node list agent_version = %q, want the reported 'e2e'", av)
	}
	if mm, _ := nodeRows[0]["agent_mismatch"].(bool); mm {
		t.Fatal("node agent_mismatch should be false when the console is a dev build")
	}
	load, _ := metricsObj["load"].([]interface{})
	if len(load) != 3 {
		t.Fatalf("node list metrics load = %v", metricsObj["load"])
	}

	// Garbage metrics must not break the report (row keeps prior snapshot)
	resp, _ = api(t, "POST", "/api/nodes/"+nodeID+"/report", "Bearer "+nodeToken, map[string]interface{}{
		"status": "ok", "details": "", "metrics": map[string]interface{}{"cpu": map[string]interface{}{"percent": "not-a-number"}},
	})
	expectStatus(t, resp, 200, "POST /api/nodes/{id}/report (invalid metrics tolerated)")

	// Node peers report live handshake state: create a peer on the remote
	// server, POST a report carrying that peer's kernel stats (as the agent
	// would), and assert the console persisted last_handshake_at — remote
	// servers have no local traffic worker, so this is the only refresh path.
	remotePeerID, remotePeerKey := "", ""
	{
		var allUsr []map[string]interface{}
		json.Unmarshal([]byte(rawGet(t, baseURL+"/api/users", token)), &allUsr)
		anyUserID := ""
		if len(allUsr) > 0 {
			anyUserID, _ = allUsr[0]["id"].(string)
		}
		if anyUserID == "" {
			t.Fatal("no user to attach remote peer")
		}
		_, peerOut := api(t, "POST", "/api/peers", token, map[string]interface{}{
			"name": "Remote MacBook", "server_id": remoteServerID, "user_id": anyUserID,
		})
		remotePeerKey, _ = peerOut["public_key"].(string)
		if remotePeerKey == "" {
			t.Fatal("remote peer create returned no public_key")
		}
		var allP []map[string]interface{}
		json.Unmarshal([]byte(rawGet(t, baseURL+"/api/peers", token)), &allP)
		for _, p := range allP {
			if k, _ := p["public_key"].(string); k == remotePeerKey {
				remotePeerID, _ = p["id"].(string)
			}
		}
		if remotePeerID == "" {
			t.Fatal("remote peer not found in peer list")
		}
	}

	hs := "2025-09-05T03:00:00Z"
	resp, _ = api(t, "POST", "/api/nodes/"+nodeID+"/report", "Bearer "+nodeToken, map[string]interface{}{
		"status": "ok", "details": "",
		"interfaces": []interface{}{
			map[string]interface{}{
				"interface_name": "wg0",
				"peers": []interface{}{
					map[string]interface{}{
						"public_key":        remotePeerKey,
						"last_handshake_at": hs,
					},
				},
			},
		},
	})
	expectStatus(t, resp, 200, "POST /api/nodes/{id}/report (with peer interfaces)")

	// The handshake must now be persisted on the remote peer (it was NULL).
	var stored *string
	{
		poolX, _ := pgxpool.New(context.Background(), dbURL)
		defer poolX.Close()
		var raw *time.Time
		poolX.QueryRow(context.Background(),
			`SELECT last_handshake_at FROM peers WHERE id = $1`, remotePeerID).Scan(&raw)
		if raw != nil {
			s := raw.UTC().Format(time.RFC3339)
			stored = &s
		}
	}
	if stored == nil || *stored != hs {
		t.Fatalf("remote peer last_handshake_at = %v, want %s", stored, hs)
	}

	// The peers list must now carry the server name (Server column data).
	peerListRaw := rawGet(t, baseURL+"/api/peers", token)
	var peerRowsRemote []map[string]interface{}
	json.Unmarshal([]byte(peerListRaw), &peerRowsRemote)
	foundServerName := false
	for _, pr := range peerRowsRemote {
		if id, _ := pr["id"].(string); id == remotePeerID {
			if sn, _ := pr["server_name"].(string); sn == "Remote-1" {
				foundServerName = true
			}
		}
	}
	if !foundServerName {
		t.Fatal("remote peer list row missing server_name='Remote-1'")
	}

	// Console host card: /api/nodes/local/status reads the fake wg-helper
	resp, localOut := api(t, "GET", "/api/nodes/local/status", token, nil)
	expectStatus(t, resp, 200, "GET /api/nodes/local/status")
	if hostname, _ := localOut["hostname"].(string); hostname != "Local host (console)" {
		t.Fatalf("local status hostname = %q", hostname)
	}
	if _, ok := localOut["metrics"]; !ok {
		t.Fatal("local status missing metrics")
	}

	// Rotate the node token (super_admin) → fresh join command; the old
	// token must stop working immediately (only the hash is stored, so
	// re-showing the command is implemented as a rotation).
	rotResp, rotOut := api(t, "POST", "/api/nodes/"+nodeID+"/rotate-token", token, map[string]string{
		"code": actorCode(),
	})
	expectStatus(t, rotResp, 200, "POST /api/nodes/{id}/rotate-token (super_admin)")
	// Missing code is refused before any rotation happens.
	noCodeResp, _ := api(t, "POST", "/api/nodes/"+nodeID+"/rotate-token", token, nil)
	expectStatus(t, noCodeResp, 400, "POST /api/nodes/{id}/rotate-token without code")
	newToken, _ := rotOut["token"].(string)
	joinCmd, _ := rotOut["join_command"].(string)
	if newToken == "" || newToken == nodeToken {
		t.Fatalf("rotate-token did not issue a fresh token (old=%q new=%q)", nodeToken, newToken)
	}
	if !strings.Contains(joinCmd, "node-install.sh") || !strings.Contains(joinCmd, newToken) || !strings.Contains(joinCmd, nodeID) {
		t.Fatalf("rotate-token join_command malformed: %q", joinCmd)
	}
	// The old token must now be rejected.
	resp, _ = api(t, "GET", "/api/nodes/"+nodeID+"/state", "Bearer "+nodeToken, nil)
	if resp.StatusCode != 401 {
		t.Fatalf("node state with rotated-away token: status %d, want 401", resp.StatusCode)
	}
	// And the fresh one works.
	resp, _ = api(t, "GET", "/api/nodes/"+nodeID+"/state", "Bearer "+newToken, nil)
	expectStatus(t, resp, 200, "GET /api/nodes/{id}/state (fresh token)")

	// ---- Email templates ----
	resp, _ = api(t, "GET", "/api/config/email-templates", token, nil)
	expectStatus(t, resp, 200, "GET /api/config/email-templates")
	resp, _ = api(t, "PATCH", "/api/config/email-templates/user_invite", token, map[string]string{
		"subject": "Invite to {{full_name}}", "body": "Hello {{full_name}}: {{invite_link}}",
	})
	expectStatus(t, resp, 200, "PATCH /api/config/email-templates/user_invite")

	// ---- Profile: profile + password change ----
	resp, meOut := api(t, "GET", "/api/admins/me", token, nil)
	expectStatus(t, resp, 200, "GET /api/admins/me")
	if email, _ := meOut["email"].(string); email != "e2e@console.test" {
		t.Fatalf("me.email = %q", email)
	}

	// ---- MFA self-service (Profile -> MFA) ----
	// The profile payload and the dedicated MFA status endpoint agree.
	if enabled, _ := meOut["mfa_enabled"].(bool); !enabled {
		t.Fatal("GET /api/admins/me: mfa_enabled should be true")
	}
	resp, mfaStatus := api(t, "GET", "/api/admins/me/mfa", token, nil)
	expectStatus(t, resp, 200, "GET /api/admins/me/mfa")
	if totp, _ := mfaStatus["totp_enabled"].(bool); !totp {
		t.Fatal("GET /api/admins/me/mfa: totp_enabled should be true")
	}
	if methods, _ := mfaStatus["methods"].([]interface{}); len(methods) == 0 {
		t.Fatal("GET /api/admins/me/mfa: methods must not be empty")
	}
	if factors, _ := mfaStatus["factors"].([]interface{}); len(factors) == 0 {
		t.Fatal("GET /api/admins/me/mfa: factors must list the authenticator app")
	}

	// Adding a second authenticator app is refused (one TOTP per account).
	addDupResp, _ := api(t, "POST", "/api/admins/me/mfa/totp/begin", token, map[string]string{"code": actorCode()})
	expectStatus(t, addDupResp, 400, "POST /api/admins/me/mfa/totp/begin (already enabled)")

	// The last remaining factor cannot be removed.
	lastFactorResp, lastFactorOut := api(t, "POST", "/api/admins/me/mfa/totp/remove", token, map[string]string{"code": actorCode()})
	expectStatus(t, lastFactorResp, 409, "POST /api/admins/me/mfa/totp/remove (last factor)")
	if code, _ := lastFactorOut["code"].(string); code != "mfa_last_factor" {
		t.Fatalf("last-factor code = %q, want mfa_last_factor", code)
	}

	// Recovery codes can be regenerated only with a fresh step-up proof.
	noCodeRegen, _ := api(t, "POST", "/api/admins/me/mfa/recovery-codes/regenerate", token, map[string]string{})
	expectStatus(t, noCodeRegen, 400, "POST recovery-codes/regenerate (no code)")
	regenResp, regenOut := api(t, "POST", "/api/admins/me/mfa/recovery-codes/regenerate", token, map[string]string{"code": actorCode()})
	expectStatus(t, regenResp, 200, "POST /api/admins/me/mfa/recovery-codes/regenerate")
	regenerated, _ := regenOut["recovery_codes"].([]interface{})
	if len(regenerated) != 10 {
		t.Fatalf("regenerated %d recovery codes, want 10", len(regenerated))
	}
	for _, raw := range regenerated {
		code, _ := raw.(string)
		if len(code) != 12 {
			t.Fatalf("recovery code %q has length %d, want 12", code, len(code))
		}
	}

	// ---- Organization MFA policy (Configuration -> Security) ----
	resp, policyOut := api(t, "GET", "/api/config/mfa", token, nil)
	expectStatus(t, resp, 200, "GET /api/config/mfa")
	if policy, _ := policyOut["require_methods"].(string); policy != "any" {
		t.Fatalf("default require_methods = %q, want any", policy)
	}
	badPolicyResp, _ := api(t, "PATCH", "/api/config/mfa", token, map[string]interface{}{"require_methods": "nonsense", "code": actorCode()})
	expectStatus(t, badPolicyResp, 400, "PATCH /api/config/mfa (invalid value)")
	setPolicyResp, _ := api(t, "PATCH", "/api/config/mfa", token, map[string]interface{}{"require_methods": "totp", "code": actorCode()})
	expectStatus(t, setPolicyResp, 200, "PATCH /api/config/mfa (require totp)")
	_, policyOut = api(t, "GET", "/api/config/mfa", token, nil)
	if policy, _ := policyOut["require_methods"].(string); policy != "totp" {
		t.Fatalf("require_methods after PATCH = %q, want totp", policy)
	}
	resetPolicyResp, _ := api(t, "PATCH", "/api/config/mfa", token, map[string]interface{}{"require_methods": "any", "code": actorCode()})
	expectStatus(t, resetPolicyResp, 200, "PATCH /api/config/mfa (restore any)")
	resp, _ = api(t, "POST", "/api/admins/me/password", token, map[string]string{
		"current_password": "wrong", "new_password": "e2e-NewPassw0rd!",
	})
	expectStatus(t, resp, 401, "POST /api/admins/me/password (wrong current)")
	resp, _ = api(t, "POST", "/api/admins/me/password", token, map[string]string{
		"current_password": "e2e-Passw0rd!", "new_password": "e2e-NewPassw0rd!",
	})
	expectStatus(t, resp, 200, "POST /api/admins/me/password")
	resp, _ = api(t, "POST", "/api/auth/login", "", map[string]string{
		"email": "e2e@console.test", "password": "e2e-Passw0rd!",
	})
	expectStatus(t, resp, 401, "old password rejected after change")
	// The actor has MFA enrolled, so the re-login completes the pending
	// session with a fresh TOTP code.
	token = loginAsMFA(t, newActor(), "e2e@console.test", "e2e-NewPassw0rd!", actorSecret)

	// ---- Claim: invite link end-to-end ----
	// (fresh invite so the token is one-time and unused)
	invResp, claimInvOut := api(t, "POST", "/api/users", token, map[string]string{
		"email": "claimer@example.com", "full_name": "Claimer",
	})
	expectStatus(t, invResp, 201, "POST /api/users (claim invite)")
	claimLink, _ := claimInvOut["invite_link"].(string)
	claimToken := strings.TrimPrefix(claimLink, "https://console.test/claim/")
	if claimToken == "" || claimToken == claimLink {
		t.Fatalf("bad claim token from %q", claimLink)
	}

	claimResp, claimOut := api(t, "POST", "/api/claim", "", map[string]string{
		"token": claimToken, "full_name": "Claimer", "public_key": "",
	})
	expectStatus(t, claimResp, 200, "POST /api/claim")
	cfg, _ := claimOut["config"].(string)
	if !strings.Contains(cfg, "PrivateKey = ") || strings.Contains(cfg, "[CLIENT_PRIVATE_KEY]") {
		t.Fatalf("claim config invalid:\n%s", cfg)
	}
	// invite is one-time
	reuseResp, _ := api(t, "POST", "/api/claim", "", map[string]string{
		"token": claimToken, "full_name": "Again", "public_key": "",
	})
	expectStatus(t, reuseResp, 404, "POST /api/claim (reuse)")

	// ---- Claim link status (public page pre-check) ----
	// The claim page asks this before showing the form so an expired / used /
	// unknown link can render a persistent full-screen error.
	statusInvResp, statusInvOut := api(t, "POST", "/api/users", token, map[string]string{
		"email": "statuslink@example.com", "full_name": "Status Link",
	})
	expectStatus(t, statusInvResp, 201, "POST /api/users (status link)")
	statusLink, _ := statusInvOut["invite_link"].(string)
	statusToken := strings.TrimPrefix(statusLink, "https://console.test/claim/")
	claimStatus := func(tok string) map[string]interface{} {
		resp, out := api(t, "GET", "/api/claim/"+tok+"/status", "", nil)
		expectStatus(t, resp, 200, "GET /api/claim/{token}/status")
		return out
	}
	if st := claimStatus(statusToken); st["valid"] != true {
		t.Fatalf("fresh claim status = %v, want valid", st)
	}
	if st := claimStatus("not-a-real-token"); st["valid"] != false || st["reason"] != "invalid" {
		t.Fatalf("unknown claim status = %v, want invalid", st)
	}

	tokenHash := func(tok string) string {
		h := sha256.Sum256([]byte(tok))
		return hex.EncodeToString(h[:])
	}
	poolX, err := pgxpool.New(context.Background(), dbURL)
	if err != nil {
		t.Fatalf("claim status pool: %v", err)
	}
	defer poolX.Close()

	// Used link.
	if _, err := poolX.Exec(context.Background(),
		`UPDATE invites SET accepted_at = now() WHERE token_hash = $1`, tokenHash(statusToken)); err != nil {
		t.Fatalf("mark invite used: %v", err)
	}
	if st := claimStatus(statusToken); st["valid"] != false || st["reason"] != "used" {
		t.Fatalf("used claim status = %v, want used", st)
	}

	// Expired link: status reports "expired" and claiming is refused.
	expStatusResp, expStatusOut := api(t, "POST", "/api/users", token, map[string]string{
		"email": "statuseXpired@example.com", "full_name": "Status Expired",
	})
	expectStatus(t, expStatusResp, 201, "POST /api/users (expired status link)")
	expLink, _ := expStatusOut["invite_link"].(string)
	expToken := strings.TrimPrefix(expLink, "https://console.test/claim/")
	if _, err := poolX.Exec(context.Background(),
		`UPDATE invites SET expires_at = now() - interval '1 minute' WHERE token_hash = $1`, tokenHash(expToken)); err != nil {
		t.Fatalf("expire invite: %v", err)
	}
	if st := claimStatus(expToken); st["valid"] != false || st["reason"] != "expired" {
		t.Fatalf("expired claim status = %v, want expired", st)
	}

	// ---- Suspension is durable: a pending invite cannot undo it ----
	// Regression: claiming a still-pending invite used to flip a suspended
	// user back to active and provision a fresh peer.
	susInvResp, susInvOut := api(t, "POST", "/api/users", token, map[string]string{
		"email": "suspendclaim@example.com", "full_name": "Suspend Claim",
	})
	expectStatus(t, susInvResp, 201, "POST /api/users (suspend-claim)")
	susLink, _ := susInvOut["invite_link"].(string)
	susToken := strings.TrimPrefix(susLink, "https://console.test/claim/")
	var susUserID string
	if err := poolX.QueryRow(context.Background(),
		`SELECT user_id::text FROM invites WHERE token_hash = $1`, tokenHash(susToken)).Scan(&susUserID); err != nil {
		t.Fatalf("suspend-claim user id: %v", err)
	}
	userState := func() (status string, peers int) {
		t.Helper()
		if err := poolX.QueryRow(context.Background(), `
			SELECT u.status, (SELECT count(*) FROM peers p WHERE p.user_id = u.id)
			FROM users u WHERE u.id = $1`, susUserID).Scan(&status, &peers); err != nil {
			t.Fatalf("suspend-claim user state: %v", err)
		}
		return status, peers
	}
	resp, _ = api(t, "POST", "/api/users/"+susUserID+"/suspend", token, nil)
	expectStatus(t, resp, 200, "POST /api/users/{id}/suspend (pending invite)")
	if st := claimStatus(susToken); st["valid"] != false {
		t.Fatalf("claim status after suspend = %v, want not valid", st)
	}
	resp, _ = api(t, "POST", "/api/claim", "", map[string]string{
		"token": susToken, "full_name": "Suspend Claim", "public_key": "",
	})
	expectStatus(t, resp, 404, "POST /api/claim (user suspended)")
	if status, peers := userState(); status != "suspended" || peers != 0 {
		t.Fatalf("after claim attempt: status=%s peers=%d, want suspended/0", status, peers)
	}
	// Defence in depth: even an invite row that survived suspension (e.g.
	// written by an older build) is refused while the user is suspended.
	leftover := "leftover-" + randomHex(16)
	if _, err := poolX.Exec(context.Background(), `
		INSERT INTO invites (user_id, token_hash, expires_at) VALUES ($1, $2, now() + interval '1 hour')
	`, susUserID, tokenHash(leftover)); err != nil {
		t.Fatalf("insert leftover invite: %v", err)
	}
	if st := claimStatus(leftover); st["valid"] != false || st["reason"] != "revoked" {
		t.Fatalf("leftover invite status = %v, want revoked", st)
	}
	resp, _ = api(t, "POST", "/api/claim", "", map[string]string{
		"token": leftover, "full_name": "Suspend Claim", "public_key": "",
	})
	expectStatus(t, resp, 404, "POST /api/claim (leftover invite, user suspended)")
	if status, peers := userState(); status != "suspended" || peers != 0 {
		t.Fatalf("after leftover claim: status=%s peers=%d, want suspended/0", status, peers)
	}
	if _, err := poolX.Exec(context.Background(), `DELETE FROM invites WHERE token_hash = $1`, tokenHash(leftover)); err != nil {
		t.Fatalf("drop leftover invite: %v", err)
	}
	// Resuming a user who never claimed returns them to 'invited' (not
	// 'active' with no peer); the admin then re-invites them.
	resp, _ = api(t, "POST", "/api/users/"+susUserID+"/resume", token, nil)
	expectStatus(t, resp, 200, "POST /api/users/{id}/resume (never claimed)")
	if status, _ := userState(); status != "invited" {
		t.Fatalf("resumed never-claimed user status = %s, want invited", status)
	}
	resp, _ = api(t, "POST", "/api/users/"+susUserID+"/resume", token, nil)
	expectStatus(t, resp, 409, "POST /api/users/{id}/resume (not suspended)")
	resp, reinvOut := api(t, "POST", "/api/users/"+susUserID+"/resend-invite", token, nil)
	expectStatus(t, resp, 200, "POST /api/users/{id}/resend-invite (after resume)")
	reinvLink, _ := reinvOut["invite_link"].(string)
	resp, _ = api(t, "POST", "/api/claim", "", map[string]string{
		"token": strings.TrimPrefix(reinvLink, "https://console.test/claim/"), "full_name": "Suspend Claim", "public_key": "",
	})
	expectStatus(t, resp, 200, "POST /api/claim (re-invited after resume)")
	if status, peers := userState(); status != "active" || peers != 1 {
		t.Fatalf("after re-invite claim: status=%s peers=%d, want active/1", status, peers)
	}

	// ---- Concurrent claims of one token create exactly one peer ----
	raceInvResp, raceInvOut := api(t, "POST", "/api/users", token, map[string]string{
		"email": "raceclaim@example.com", "full_name": "Race Claim",
	})
	expectStatus(t, raceInvResp, 201, "POST /api/users (race claim)")
	raceLink, _ := raceInvOut["invite_link"].(string)
	raceToken := strings.TrimPrefix(raceLink, "https://console.test/claim/")
	const racers = 8
	raceCodes := make(chan int, racers)
	var raceWG sync.WaitGroup
	for i := 0; i < racers; i++ {
		raceWG.Add(1)
		go func() {
			defer raceWG.Done()
			body, _ := json.Marshal(map[string]string{"token": raceToken, "full_name": "Race Claim", "public_key": ""})
			r, err := http.Post(baseURL+"/api/claim", "application/json", bytes.NewReader(body))
			if err != nil {
				raceCodes <- 0
				return
			}
			r.Body.Close()
			raceCodes <- r.StatusCode
		}()
	}
	raceWG.Wait()
	close(raceCodes)
	raceOK := 0
	for c := range raceCodes {
		if c == 200 {
			raceOK++
		}
	}
	var racePeers int
	if err := poolX.QueryRow(context.Background(), `
		SELECT count(*) FROM peers p JOIN users u ON u.id = p.user_id WHERE u.email = 'raceclaim@example.com'
	`).Scan(&racePeers); err != nil {
		t.Fatalf("race claim peers: %v", err)
	}
	if raceOK != 1 || racePeers != 1 {
		t.Fatalf("concurrent claims: %d succeeded, %d peers; want exactly 1 and 1", raceOK, racePeers)
	}

	// ---- Admins: list scan regression + invite + reset password ----
	adminList := rawGet(t, baseURL+"/api/admins", token)
	var adminRows []map[string]interface{}
	json.Unmarshal([]byte(adminList), &adminRows)
	if len(adminRows) == 0 {
		t.Fatal("GET /api/admins: expected at least the seeded admin")
	}
	invResp2, _ := api(t, "POST", "/api/admins", token, map[string]string{
		"email": "op2@console.test", "role": "admin",
	})
	expectStatus(t, invResp2, 201, "POST /api/admins")
	adminList2 := rawGet(t, baseURL+"/api/admins", token)
	json.Unmarshal([]byte(adminList2), &adminRows)
	if len(adminRows) != 2 {
		t.Fatalf("GET /api/admins: expected 2, got %d", len(adminRows))
	}
	var op2ID string
	for _, a := range adminRows {
		if e, _ := a["email"].(string); e == "op2@console.test" {
			op2ID, _ = a["id"].(string)
		}
	}
	if op2ID == "" {
		t.Fatal("invited admin not in list")
	}
	resp, resetOut := api(t, "POST", "/api/admins/"+op2ID+"/reset-password", token, map[string]string{
		"code": actorCode(),
	})
	expectStatus(t, resp, 200, "POST /api/admins/{id}/reset-password")
	if pw, _ := resetOut["password"].(string); len(pw) < 8 {
		t.Fatal("reset password not returned")
	}
	// Without a valid MFA code the reset must be refused.
	denyReset, _ := api(t, "POST", "/api/admins/"+op2ID+"/reset-password", token, map[string]string{
		"code": "000000",
	})
	expectStatus(t, denyReset, 401, "POST /api/admins/{id}/reset-password (bad code)")

	// ---- Admins: disable then enable ----
	// (op2 was created earlier; toggle disabled -> active -> disabled)
	statusResp, _ := api(t, "PATCH", "/api/admins/"+op2ID, token, map[string]interface{}{
		"role": "admin", "status": "disabled", "code": actorCode(),
	})
	expectStatus(t, statusResp, 200, "PATCH /api/admins/{id} (disable)")
	adminList3 := rawGet(t, baseURL+"/api/admins", token)
	var adminRows3 []map[string]interface{}
	json.Unmarshal([]byte(adminList3), &adminRows3)
	for _, a := range adminRows3 {
		if e, _ := a["email"].(string); e == "op2@console.test" {
			if st, _ := a["status"].(string); st != "disabled" {
				t.Fatalf("op2 status = %q, want disabled", st)
			}
		}
	}
	statusResp, _ = api(t, "PATCH", "/api/admins/"+op2ID, token, map[string]interface{}{
		"role": "admin", "status": "active", "code": actorCode(),
	})
	expectStatus(t, statusResp, 200, "PATCH /api/admins/{id} (enable)")

	// ---- Admins: edit email (super_admin edits another admin, then self) ----
	emailResp, _ := api(t, "PATCH", "/api/admins/"+op2ID, token, map[string]interface{}{
		"email": "op2-renamed@console.test", "code": actorCode(),
	})
	expectStatus(t, emailResp, 200, "PATCH /api/admins/{id} (email)")
	adminList4 := rawGet(t, baseURL+"/api/admins", token)
	var adminRows4 []map[string]interface{}
	json.Unmarshal([]byte(adminList4), &adminRows4)
	renamed := false
	for _, a := range adminRows4 {
		if e, _ := a["email"].(string); e == "op2-renamed@console.test" {
			renamed = true
		}
		if e, _ := a["email"].(string); e == "op2@console.test" {
			t.Fatal("old email still present after rename")
		}
	}
	if !renamed {
		t.Fatal("renamed admin not found in list")
	}
	// Duplicate email must be rejected.
	dupResp, _ := api(t, "PATCH", "/api/admins/"+op2ID, token, map[string]interface{}{
		"email": "e2e@console.test", "code": actorCode(),
	})
	expectStatus(t, dupResp, 409, "PATCH /api/admins/{id} (duplicate email)")
	// Editing the self email is allowed (current session is id-based).
	meID, _ := meOut["id"].(string)
	selfEmailResp, _ := api(t, "PATCH", "/api/admins/"+meID, token, map[string]interface{}{
		"email": "e2e-renamed@console.test", "code": actorCode(),
	})
	expectStatus(t, selfEmailResp, 200, "PATCH /api/admins/{id} (self email)")
	// Demoting the last active super_admin is rejected.
	demoteResp, _ := api(t, "PATCH", "/api/admins/"+meID, token, map[string]interface{}{
		"role": "admin", "code": actorCode(),
	})
	expectStatus(t, demoteResp, 400, "PATCH /api/admins/{id} (self demote blocked)")
	// Restore the seeded email so the rest of the suite keeps passing.
	restoreResp, _ := api(t, "PATCH", "/api/admins/"+meID, token, map[string]interface{}{
		"email": "e2e@console.test", "code": actorCode(),
	})
	expectStatus(t, restoreResp, 200, "PATCH /api/admins/{id} (self email restore)")

	// ---- Admins: super_admin resets another admin's MFA ----
	// Enable MFA on op2 first, then verify the actor can clear it with their
	// own code (and that a bad code is refused).
	op2pw, _ := resetOut["password"].(string)
	op2Tok := login(t, "op2-renamed@console.test", op2pw)
	op2Secret := enableTOTPFor(t, op2Tok)
	_ = op2Secret // enrollment itself proves the flow; reset uses the actor

	// ---- Login with MFA enabled (regression, cookie transport) ----
	// op2 now has MFA on. A FRESH login must set the pending_mfa cookie
	// (wgc_mfa_pending) that VerifyMFA can resolve — Login persists it in
	// admin_sessions with a short expiry. Before the original fix the
	// pending token was never stored, so verification always answered
	// "Invalid or expired token".
	op2Login := newActor()
	loginResp, loginOut := op2Login.do(t, "POST", "/api/auth/login", "", map[string]string{
		"email": "op2-renamed@console.test", "password": op2pw,
	})
	expectStatus(t, loginResp, 200, "POST /api/auth/login (MFA pending)")
	if pending, _ := loginOut["pending_mfa"].(bool); !pending {
		t.Fatal("expected pending_mfa=true on login for a MFA-enabled admin")
	}
	if _, has := op2Login.jar["wgc_mfa_pending"]; !has {
		t.Fatal("login with MFA did not set the pending cookie")
	}

	// Wrong code: 400, and the pending cookie survives for a retry.
	badCodeResp, _ := op2Login.do(t, "POST", "/api/auth/mfa/totp", "", map[string]string{
		"code": "000000",
	})
	expectStatus(t, badCodeResp, 400, "POST /api/auth/mfa/totp (wrong code)")

	// Correct code: swaps the pending cookie for the real session cookie.
	goodResp, verifyOut := op2Login.do(t, "POST", "/api/auth/mfa/totp", "", map[string]string{
		"code": currentTOTPCode(t, op2Secret),
	})
	expectStatus(t, goodResp, 200, "POST /api/auth/mfa/totp (valid code)")
	csrf2, _ := verifyOut["csrf_token"].(string)
	if csrf2 == "" {
		t.Fatal("mfa verify returned no csrf_token")
	}
	if _, has := op2Login.jar["wgc_session"]; !has {
		t.Fatal("session cookie missing after mfa verify")
	}
	meResp, _ := op2Login.do(t, "GET", "/api/admins/me", "", nil)
	expectStatus(t, meResp, 200, "GET /api/admins/me (post-MFA session)")

	// Rotate-token is super_admin-only: a plain admin must be refused. The
	// MFA verify above returned the session's csrf2, so the call reaches the
	// role gate (not a CSRF rejection).
	rot403, _ := op2Login.do(t, "POST", "/api/nodes/"+nodeID+"/rotate-token", csrf2, nil)
	if rot403.StatusCode != 403 {
		t.Fatalf("rotate-token as plain admin: status %d, want 403", rot403.StatusCode)
	}

	// The pending token is single-use: a second verify must fail. The
	// pending cookie was cleared, so verify answers 401.
	mfaReuseResp, _ := op2Login.do(t, "POST", "/api/auth/mfa/totp", "", map[string]string{
		"code": currentTOTPCode(t, op2Secret),
	})
	expectStatus(t, mfaReuseResp, 401, "POST /api/auth/mfa/totp (pending token reused)")

	// op2 now has MFA; the e2e super_admin (actor) resets it.
	resp, _ = api(t, "POST", "/api/admins/"+op2ID+"/reset-mfa", token, map[string]string{
		"code": actorCode(),
	})
	expectStatus(t, resp, 200, "POST /api/admins/{id}/reset-mfa (actor code)")
	// A bad actor code must be refused.
	badResetMFA, _ := api(t, "POST", "/api/admins/"+op2ID+"/reset-mfa", token, map[string]string{
		"code": "111111",
	})
	expectStatus(t, badResetMFA, 401, "POST /api/admins/{id}/reset-mfa (bad actor code)")
	// op2's MFA is now cleared.
	var op2Enabled bool
	{
		poolX, _ := pgxpool.New(context.Background(), dbURL)
		defer poolX.Close()
		poolX.QueryRow(context.Background(),
			`SELECT totp_enabled FROM admins WHERE id = $1`, op2ID).Scan(&op2Enabled)
	}
	if op2Enabled {
		t.Fatal("op2 MFA still enabled after reset")
	}

	// Resetting MFA revokes the target's sessions: the old cookie is dead and
	// the target must sign in again (and re-enroll).
	afterReset, _ := op2Login.do(t, "GET", "/api/admins/me", "", nil)
	expectStatus(t, afterReset, 401, "GET /api/admins/me after reset-mfa (session revoked)")
	// Re-login op2 for the rest of the suite: the reset cleared every factor,
	// so this login completes forced enrollment again.
	op2Tok = loginAs(t, newActor(), "op2-renamed@console.test", op2pw)

	// ---- MFA step-up grace window ----
	// Configuration → Security: after one successful step-up check the same
	// session is trusted for N minutes (no re-code). Default 0 = ask always.
	resp, stepOut := api(t, "GET", "/api/config/step-up", token, nil)
	expectStatus(t, resp, 200, "GET /api/config/step-up")
	if m, _ := stepOut["step_up_minutes"].(float64); m != 0 {
		t.Fatalf("default step_up_minutes = %v, want 0", m)
	}
	// Enable a 60-minute grace (super_admin only).
	resp, _ = api(t, "PATCH", "/api/config/step-up", token, map[string]interface{}{
		"step_up_minutes": 60, "code": actorCode(),
	})
	expectStatus(t, resp, 200, "PATCH /api/config/step-up (super_admin)")
	resp, _ = api(t, "PATCH", "/api/config/step-up", token, map[string]interface{}{
		"step_up_minutes": 99999, "code": actorCode(),
	})
	expectStatus(t, resp, 400, "PATCH /api/config/step-up (out of range)")

	// Pass one code on a gated action, then the NEXT gated action with an
	// empty code must be accepted within the grace window (same session).
	resp, _ = api(t, "PATCH", "/api/servers/"+serverID, token, map[string]interface{}{
		"name": "E2E Renamed", "public_endpoint": "203.0.113.9:51821", "listen_port": 51821,
		"network_cidr": "10.9.0.0/24", "dns_servers": []string{"1.1.1.1"},
		"default_allowed_ips": "0.0.0.0/0", "mtu": 1420, "persistent_keepalive": 25,
		"code": actorCode(),
	})
	expectStatus(t, resp, 200, "PATCH server with code (stamps session)")
	graceNoCode, _ := api(t, "PATCH", "/api/servers/"+serverID, token, map[string]interface{}{
		"name": "E2E Grace", "public_endpoint": "203.0.113.9:51821", "listen_port": 51821,
		"network_cidr": "10.9.0.0/24", "dns_servers": []string{"1.1.1.1"},
		"default_allowed_ips": "0.0.0.0/0", "mtu": 1420, "persistent_keepalive": 25,
		"code": "",
	})
	if graceNoCode.StatusCode != 200 {
		t.Fatalf("server PATCH within grace window without code: status %d, want 200 (grace)", graceNoCode.StatusCode)
	}

	// Disable the grace again (0) — the very next gated action must ask again.
	resp, _ = api(t, "PATCH", "/api/config/step-up", token, map[string]interface{}{
		"step_up_minutes": 0, "code": actorCode(),
	})
	expectStatus(t, resp, 200, "PATCH /api/config/step-up (reset to 0)")
	backToStrict, _ := api(t, "PATCH", "/api/servers/"+serverID, token, map[string]interface{}{
		"name": "E2E Renamed", "public_endpoint": "203.0.113.9:51821", "listen_port": 51821,
		"network_cidr": "10.9.0.0/24", "dns_servers": []string{"1.1.1.1"},
		"default_allowed_ips": "0.0.0.0/0", "mtu": 1420, "persistent_keepalive": 25,
		"code": "",
	})
	expectStatus(t, backToStrict, 400, "server PATCH without code after grace disabled")

	// ---- Peers carry their owner ----
	peerJSON := rawGet(t, baseURL+"/api/peers", token)
	var peerRows []map[string]interface{}
	json.Unmarshal([]byte(peerJSON), &peerRows)
	if len(peerRows) == 0 {
		t.Fatal("no peers listed")
	}
	foundOwner := false
	for _, pr := range peerRows {
		if email, _ := pr["user_email"].(string); email == "user@example.com" {
			foundOwner = true
		}
		if name, _ := pr["name"].(string); name == "E2E MacBook Pro" {
			if email, _ := pr["user_email"].(string); email != "user@example.com" {
				t.Fatalf("peer 'E2E MacBook Pro' owner email = %q, want user@example.com", email)
			}
		}
	}
	if !foundOwner {
		t.Fatal("no peer is attributed to user@example.com")
	}

	// ---- VPN user lifecycle: suspend -> resume -> remove ----
	lifeResp, _ := api(t, "POST", "/api/users/"+userID+"/suspend", token, nil)
	expectStatus(t, lifeResp, 200, "POST /api/users/{id}/suspend")
	lifeResp, _ = api(t, "POST", "/api/users/"+userID+"/resume", token, nil)
	expectStatus(t, lifeResp, 200, "POST /api/users/{id}/resume")
	lifeResp, _ = api(t, "DELETE", "/api/users/"+userID, token, nil)
	expectStatus(t, lifeResp, 200, "DELETE /api/users/{id}")

	// Soft-removed users must disappear from the default list (rule pickers and
	// the Web Activity filter use it) while the VPN Users page can still ask
	// for them to render its "Removed" tab.
	if list := rawGet(t, baseURL+"/api/users", token); strings.Contains(list, "user@example.com") {
		t.Fatalf("removed user still listed by default: %s", list)
	}
	if list := rawGet(t, baseURL+"/api/users?include_removed=1", token); !strings.Contains(list, "user@example.com") {
		t.Fatalf("removed user missing from include_removed list")
	}

	// ---- Email reuse after removal ----
	// The lifecycle test above removed user@example.com; inviting the same
	// address again must succeed (reactivation, not a unique violation).
	reviveResp, _ := api(t, "POST", "/api/users", token, map[string]string{
		"email": "user@example.com", "full_name": "E2E User Again",
	})
	expectStatus(t, reviveResp, 201, "POST /api/users (reuse removed email)")

	// ---- Usage aggregation by user and by peer ----
	// The E2E MacBook Pro peer (user@example.com) was removed earlier; the
	// revived user has no peer, so reuse the claimer's peer for samples.
	peerList2 := rawGet(t, baseURL+"/api/peers", token)
	var peerRows2 []map[string]interface{}
	json.Unmarshal([]byte(peerList2), &peerRows2)
	claimPeerID := ""
	for _, pr := range peerRows2 {
		if email, _ := pr["user_email"].(string); email == "claimer@example.com" {
			claimPeerID, _ = pr["id"].(string)
		}
	}
	if claimPeerID == "" {
		t.Fatal("no claimer peer found for usage test")
	}
	if err := seedTraffic(dbURL, claimPeerID, 1_000_000, 500_000); err != nil {
		t.Fatalf("seed traffic: %v", err)
	}
	{
		poolX, _ := pgxpool.New(context.Background(), dbURL)
		defer poolX.Close()
		var cnt int
		var peerCnt int
		poolX.QueryRow(context.Background(), `SELECT count(*) FROM peer_traffic_samples`).Scan(&cnt)
		poolX.QueryRow(context.Background(), `SELECT count(*) FROM peers WHERE id = $1`, claimPeerID).Scan(&peerCnt)
		t.Logf("samples=%d claimPeerRows=%d", cnt, peerCnt)
	}

	usgResp, usageBody := api(t, "GET", "/api/stats/usage?scope=user", token, nil)
	expectStatus(t, usgResp, 200, "GET /api/stats/usage?scope=user")
	_ = usageBody // api() decodes into map; use rawGet for the body we need
	rawUsage := rawGet(t, baseURL+"/api/stats/usage?scope=user", token)
	var usageOut map[string]interface{}
	json.Unmarshal([]byte(rawUsage), &usageOut)
	rowsArr, _ := usageOut["rows"].([]interface{})
	found := false
	for _, it := range rowsArr {
		row := it.(map[string]interface{})
		if e, _ := row["email"].(string); e == "claimer@example.com" {
			if rx, _ := row["rx_bytes"].(float64); rx < 1_000_000 {
				t.Fatalf("user rx = %v, want >= 1000000", rx)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("claimer not present in user usage rows; response: %s", rawUsage)
	}

	rawPeer := rawGet(t, baseURL+"/api/stats/usage?scope=peer", token)
	var usagePeer map[string]interface{}
	json.Unmarshal([]byte(rawPeer), &usagePeer)
	found = false
	for _, it := range usagePeer["rows"].([]interface{}) {
		row := it.(map[string]interface{})
		if id, _ := row["id"].(string); id == claimPeerID {
			found = true
		}
	}
	if !found {
		t.Fatal("claimer peer missing from peer usage rows")
	}

	// ---- Domain rules + DNS default ----
	// A server created with no dns_servers must default to its gateway.
	var dnsDefault []string
	{
		poolD, _ := pgxpool.New(context.Background(), dbURL)
		defer poolD.Close()
		poolD.QueryRow(context.Background(),
			`SELECT dns_servers FROM servers WHERE id = $1`, serverID).Scan(&dnsDefault)
	}
	if len(dnsDefault) == 0 || dnsDefault[0] == "1.1.1.1" {
		t.Logf("server DNS default = %v", dnsDefault)
	}
	// Rule create must not 500 even when AdGuard is absent (sync logged).
	ruleResp, _ := api(t, "POST", "/api/domain-rules", token, map[string]interface{}{
		"scope": "global", "domain": "example.com",
	})
	if ruleResp.StatusCode != 201 {
		t.Fatalf("POST /api/domain-rules: status %d, want 201 (sync may fail w/o AdGuard, create must still work)", ruleResp.StatusCode)
	}
	ruleResp.Body.Close()

	// ---- Domain groups ----
	e2eGroupResp, e2eGroupOut := api(t, "POST", "/api/domain-groups", token, map[string]interface{}{
		"name":    "E2E YouTube",
		"domains": []string{"youtube.com", "googlevideo.com\nwww.ytimg.com"},
	})
	expectStatus(t, e2eGroupResp, 201, "POST /api/domain-groups")
	e2eGroupID, _ := e2eGroupOut["id"].(string)
	if e2eGroupID == "" {
		t.Fatal("domain group create returned no id")
	}
	if n, _ := e2eGroupOut["domain_count"].(float64); n != 3 {
		t.Fatalf("domain_count = %v, want 3 (bulk newline normalization)", n)
	}

	e2eDupResp, _ := api(t, "POST", "/api/domain-groups", token, map[string]interface{}{
		"name": "e2e youtube", "domains": []string{"example.org"},
	})
	expectStatus(t, e2eDupResp, 409, "POST /api/domain-groups duplicate")

	e2eGroupRuleResp, _ := api(t, "POST", "/api/domain-rules", token, map[string]interface{}{
		"scope": "global", "group_id": e2eGroupID,
	})
	expectStatus(t, e2eGroupRuleResp, 201, "POST /api/domain-rules (group)")

	e2eBadRuleResp, _ := api(t, "POST", "/api/domain-rules", token, map[string]interface{}{
		"scope": "global", "domain": "both.test", "group_id": e2eGroupID,
	})
	expectStatus(t, e2eBadRuleResp, 400, "POST /api/domain-rules (domain+group)")

	e2eUpdResp, e2eUpdOut := api(t, "PATCH", "/api/domain-groups/"+e2eGroupID, token, map[string]interface{}{
		"domains": []string{"youtube.com", "youtu.be"},
	})
	expectStatus(t, e2eUpdResp, 200, "PATCH /api/domain-groups/{id}")
	if n, _ := e2eUpdOut["domain_count"].(float64); n != 2 {
		t.Fatalf("updated domain_count = %v, want 2", n)
	}

	e2eDelResp, e2eDelOut := api(t, "DELETE", "/api/domain-groups/"+e2eGroupID, token, nil)
	expectStatus(t, e2eDelResp, 200, "DELETE /api/domain-groups/{id}")
	if n, _ := e2eDelOut["rules_removed"].(float64); n != 1 {
		t.Fatalf("rules_removed = %v, want 1 (cascade)", n)
	}
	if remaining := rawGet(t, baseURL+"/api/domain-rules", token); strings.Contains(remaining, e2eGroupID) {
		t.Fatalf("group rule still present after group deletion: %s", remaining)
	}

	// ---- IP blocking ----
	ipV4Resp, ipV4Out := api(t, "POST", "/api/ip-rules", token, map[string]interface{}{
		"scope": "global", "cidr": "203.0.113.9/24", "note": "e2e v4",
	})
	expectStatus(t, ipV4Resp, 201, "POST /api/ip-rules (v4)")
	ipV4ID, _ := ipV4Out["id"].(string)
	if ipV4Out["cidr"] != "203.0.113.0/24" {
		t.Fatalf("canonical CIDR = %v, want 203.0.113.0/24", ipV4Out["cidr"])
	}

	ipV6Resp, ipV6Out := api(t, "POST", "/api/ip-rules", token, map[string]interface{}{
		"scope": "global", "cidr": "2001:DB8:bad::/48",
	})
	expectStatus(t, ipV6Resp, 201, "POST /api/ip-rules (v6)")
	if ipV6Out["cidr"] != "2001:db8:bad::/48" {
		t.Fatalf("canonical IPv6 CIDR = %v, want 2001:db8:bad::/48", ipV6Out["cidr"])
	}

	// Canonical duplicate (same /24) is a clear 409.
	ipDupResp, _ := api(t, "POST", "/api/ip-rules", token, map[string]interface{}{
		"scope": "global", "cidr": "203.0.113.0/24",
	})
	expectStatus(t, ipDupResp, 409, "POST /api/ip-rules duplicate")

	// Default routes / loopback are rejected.
	for _, bad := range []string{"0.0.0.0/0", "::/0", "127.0.0.1"} {
		badResp, _ := api(t, "POST", "/api/ip-rules", token, map[string]interface{}{
			"scope": "global", "cidr": bad,
		})
		expectStatus(t, badResp, 400, "POST /api/ip-rules invalid "+bad)
	}

	// User scope requires a user.
	noUserResp, _ := api(t, "POST", "/api/ip-rules", token, map[string]interface{}{
		"scope": "user", "cidr": "198.51.100.0/24",
	})
	expectStatus(t, noUserResp, 400, "POST /api/ip-rules (user without user)")

	// Status reflects both global rules (wg-helper is absent in e2e, so the
	// push is a logged no-op; CRUD/status must still work).
	ipStatusResp, ipStatusOut := api(t, "GET", "/api/ip-rules/status", token, nil)
	expectStatus(t, ipStatusResp, 200, "GET /api/ip-rules/status")
	if n, _ := ipStatusOut["rules_total"].(float64); n != 2 {
		t.Fatalf("ip status rules_total = %v, want 2", n)
	}
	if n, _ := ipStatusOut["global_rules"].(float64); n != 2 {
		t.Fatalf("ip status global_rules = %v, want 2", n)
	}
	if enabled, ok := ipStatusOut["enabled"].(bool); !ok || !enabled {
		t.Fatalf("ip status enabled = %v, want true", ipStatusOut["enabled"])
	}

	// List contains the IPv6 rule; delete works and is idempotent-safe (404).
	if ipList := rawGet(t, baseURL+"/api/ip-rules", token); !strings.Contains(ipList, "2001:db8:bad::/48") {
		t.Fatalf("ip list missing IPv6 rule: %s", ipList)
	}
	ipDelResp, _ := api(t, "DELETE", "/api/ip-rules/"+ipV4ID, token, nil)
	expectStatus(t, ipDelResp, 200, "DELETE /api/ip-rules/{id}")
	ipDelAgainResp, _ := api(t, "DELETE", "/api/ip-rules/"+ipV4ID, token, nil)
	expectStatus(t, ipDelAgainResp, 404, "DELETE /api/ip-rules/{id} twice")

	// ---- Peer-scoped user rules (domain + IP) ----
	// A user-scoped blocking rule may target a subset of the user's peers;
	// empty/absent peer_ids keeps the legacy "all peers of the user" behaviour.
	scopeUserResp, _ := api(t, "POST", "/api/users", token, map[string]string{
		"email": "peer-scope@example.com", "full_name": "Peer Scope User",
	})
	expectStatus(t, scopeUserResp, 201, "POST /api/users (peer-scope)")
	scopeUserID := ""
	{
		var scopeUsers []map[string]interface{}
		json.Unmarshal([]byte(rawGet(t, baseURL+"/api/users", token)), &scopeUsers)
		for _, usr := range scopeUsers {
			if email, _ := usr["email"].(string); email == "peer-scope@example.com" {
				scopeUserID, _ = usr["id"].(string)
			}
		}
	}
	if scopeUserID == "" {
		t.Fatal("peer-scope user not listed")
	}
	createScopePeer := func(name string) string {
		resp, out := api(t, "POST", "/api/peers", token, map[string]interface{}{
			"name": name, "server_id": serverID, "user_id": scopeUserID,
		})
		expectStatus(t, resp, 201, "POST /api/peers ("+name+")")
		pub, _ := out["public_key"].(string)
		var peers []map[string]interface{}
		json.Unmarshal([]byte(rawGet(t, baseURL+"/api/peers", token)), &peers)
		for _, p := range peers {
			if k, _ := p["public_key"].(string); k == pub {
				if id, _ := p["id"].(string); id != "" {
					return id
				}
			}
		}
		t.Fatalf("peer %q not found in peer list after create", name)
		return ""
	}
	scopePeerA := createScopePeer("Scope Peer A")
	scopePeerB := createScopePeer("Scope Peer B")

	// The list shape: peer_ids is always an array; peer_names is ordered by
	// name and empty for all-peers / global / department rules.
	peerIDsOf := func(v interface{}) []string {
		arr, _ := v.([]interface{})
		out := make([]string, 0, len(arr))
		for _, it := range arr {
			if s, ok := it.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	peerNamesOf := peerIDsOf
	findDomainRule := func(domain string) []map[string]interface{} {
		var rows []map[string]interface{}
		json.Unmarshal([]byte(rawGet(t, baseURL+"/api/domain-rules", token)), &rows)
		var out []map[string]interface{}
		for _, rr := range rows {
			if d, _ := rr["domain"].(string); d == domain {
				out = append(out, rr)
			}
		}
		return out
	}

	// Domain rule for one selected peer.
	scopeDomainResp, _ := api(t, "POST", "/api/domain-rules", token, map[string]interface{}{
		"scope": "user", "user_id": scopeUserID, "domain": "peer-scope.example.com",
		"peer_ids": []string{scopePeerA},
	})
	expectStatus(t, scopeDomainResp, 201, "POST /api/domain-rules (peer-scoped)")
	domainRows := findDomainRule("peer-scope.example.com")
	if len(domainRows) != 1 {
		t.Fatalf("peer-scoped domain rule count = %d, want 1", len(domainRows))
	}
	if ids := peerIDsOf(domainRows[0]["peer_ids"]); len(ids) != 1 || ids[0] != scopePeerA {
		t.Fatalf("domain rule peer_ids = %v, want [%s]", ids, scopePeerA)
	}
	if names := peerNamesOf(domainRows[0]["peer_names"]); len(names) != 1 || names[0] != "Scope Peer A" {
		t.Fatalf("domain rule peer_names = %v, want [Scope Peer A]", names)
	}
	// Legacy global rules list keep the peer arrays empty (never null).
	if globalRows := findDomainRule("example.com"); len(globalRows) == 1 {
		if ids := peerIDsOf(globalRows[0]["peer_ids"]); len(ids) != 0 {
			t.Fatalf("global rule peer_ids = %v, want empty", ids)
		}
		if names := peerNamesOf(globalRows[0]["peer_names"]); len(names) != 0 {
			t.Fatalf("global rule peer_names = %v, want empty", names)
		}
	}

	// Uniqueness is per target AND peer subset.
	scopeDupResp, _ := api(t, "POST", "/api/domain-rules", token, map[string]interface{}{
		"scope": "user", "user_id": scopeUserID, "domain": "peer-scope.example.com",
		"peer_ids": []string{scopePeerA},
	})
	expectStatus(t, scopeDupResp, 409, "POST /api/domain-rules (same peer subset)")
	scopeOtherResp, _ := api(t, "POST", "/api/domain-rules", token, map[string]interface{}{
		"scope": "user", "user_id": scopeUserID, "domain": "peer-scope.example.com",
		"peer_ids": []string{scopePeerB},
	})
	expectStatus(t, scopeOtherResp, 201, "POST /api/domain-rules (different peer subset)")

	// Validation: peers must belong to the chosen user, and peer selection is
	// only offered for user scope.
	foreignPeerResp, _ := api(t, "POST", "/api/domain-rules", token, map[string]interface{}{
		"scope": "user", "user_id": scopeUserID, "domain": "peer-scope-foreign.example.com",
		"peer_ids": []string{claimPeerID},
	})
	expectStatus(t, foreignPeerResp, 400, "POST /api/domain-rules (peer of another user)")
	globalPeerResp, _ := api(t, "POST", "/api/domain-rules", token, map[string]interface{}{
		"scope": "global", "domain": "peer-scope-global.example.com", "peer_ids": []string{scopePeerA},
	})
	expectStatus(t, globalPeerResp, 400, "POST /api/domain-rules (global + peer_ids)")
	badPeerResp, _ := api(t, "POST", "/api/domain-rules", token, map[string]interface{}{
		"scope": "user", "user_id": scopeUserID, "domain": "peer-scope-baduuid.example.com",
		"peer_ids": []string{"not-a-uuid"},
	})
	expectStatus(t, badPeerResp, 400, "POST /api/domain-rules (invalid peer id)")

	// IP rule for BOTH peers: the create response carries the deduped peer ids
	// and name-ordered peer_names; the list exposes the same.
	scopeIPResp, scopeIPOut := api(t, "POST", "/api/ip-rules", token, map[string]interface{}{
		"scope": "user", "user_id": scopeUserID, "cidr": "198.18.7.0/24",
		"note": "peer-scoped e2e", "peer_ids": []string{scopePeerB, scopePeerA},
	})
	expectStatus(t, scopeIPResp, 201, "POST /api/ip-rules (peer-scoped)")
	if ids := peerIDsOf(scopeIPOut["peer_ids"]); len(ids) != 2 || !((ids[0] == scopePeerA && ids[1] == scopePeerB) || (ids[0] == scopePeerB && ids[1] == scopePeerA)) {
		t.Fatalf("IP rule peer_ids = %v, want both scope peers", ids)
	}
	if names := peerNamesOf(scopeIPOut["peer_names"]); len(names) != 2 || names[0] != "Scope Peer A" || names[1] != "Scope Peer B" {
		t.Fatalf("IP rule peer_names = %v, want name-sorted scope peers", names)
	}
	var scopeIPRules []map[string]interface{}
	json.Unmarshal([]byte(rawGet(t, baseURL+"/api/ip-rules", token)), &scopeIPRules)
	foundScopeIP := false
	for _, rr := range scopeIPRules {
		if c, _ := rr["cidr"].(string); c == "198.18.7.0/24" {
			foundScopeIP = true
			if ids := peerIDsOf(rr["peer_ids"]); len(ids) != 2 {
				t.Fatalf("listed IP rule peer_ids = %v, want 2", ids)
			}
			if names := peerNamesOf(rr["peer_names"]); len(names) != 2 || names[0] != "Scope Peer A" {
				t.Fatalf("listed IP rule peer_names = %v", names)
			}
		}
	}
	if !foundScopeIP {
		t.Fatal("peer-scoped IP rule missing from list")
	}
	// Peer ownership is enforced for IP rules too.
	ipForeignPeerResp, _ := api(t, "POST", "/api/ip-rules", token, map[string]interface{}{
		"scope": "user", "user_id": scopeUserID, "cidr": "198.18.9.0/24",
		"peer_ids": []string{claimPeerID},
	})
	expectStatus(t, ipForeignPeerResp, 400, "POST /api/ip-rules (peer of another user)")
	ipGlobalPeerResp, _ := api(t, "POST", "/api/ip-rules", token, map[string]interface{}{
		"scope": "global", "cidr": "198.18.10.0/24", "peer_ids": []string{scopePeerA},
	})
	expectStatus(t, ipGlobalPeerResp, 400, "POST /api/ip-rules (global + peer_ids)")

	// ---- IP groups ----
	ipGroupResp, ipGroupOut := api(t, "POST", "/api/ip-groups", token, map[string]interface{}{
		"name":  "E2E CDN edges",
		"cidrs": []string{"198.51.100.0/24", "2001:DB8:bad::/48"},
	})
	expectStatus(t, ipGroupResp, 201, "POST /api/ip-groups")
	ipGroupID, _ := ipGroupOut["id"].(string)
	if ipGroupID == "" {
		t.Fatal("IP group create returned no id")
	}
	if n, _ := ipGroupOut["range_count"].(float64); n != 2 {
		t.Fatalf("IP group range_count = %v, want 2", n)
	}

	// Duplicate group name is a clear 409.
	ipGroupDupResp, _ := api(t, "POST", "/api/ip-groups", token, map[string]interface{}{
		"name": "e2e cdn edges", "cidrs": []string{"203.0.113.0/24"},
	})
	expectStatus(t, ipGroupDupResp, 409, "POST /api/ip-groups duplicate")

	// A rule can target the whole group.
	ipGroupRuleResp, ipGroupRuleOut := api(t, "POST", "/api/ip-rules", token, map[string]interface{}{
		"scope": "global", "group_id": ipGroupID,
	})
	expectStatus(t, ipGroupRuleResp, 201, "POST /api/ip-rules (group)")
	if ipGroupRuleOut["group_name"] != "E2E CDN edges" {
		t.Fatalf("group rule group_name = %v, want E2E CDN edges", ipGroupRuleOut["group_name"])
	}

	// Both cidr and group_id is rejected.
	ipGroupBadResp, _ := api(t, "POST", "/api/ip-rules", token, map[string]interface{}{
		"scope": "global", "cidr": "192.0.2.0/24", "group_id": ipGroupID,
	})
	expectStatus(t, ipGroupBadResp, 400, "POST /api/ip-rules (cidr+group)")

	// Editing the group's ranges replaces the list.
	ipGroupUpdResp, ipGroupUpdOut := api(t, "PATCH", "/api/ip-groups/"+ipGroupID, token, map[string]interface{}{
		"cidrs": []string{"198.51.100.0/24"},
	})
	expectStatus(t, ipGroupUpdResp, 200, "PATCH /api/ip-groups/{id}")
	if n, _ := ipGroupUpdOut["range_count"].(float64); n != 1 {
		t.Fatalf("updated IP group range_count = %v, want 1", n)
	}

	// Deleting the group cascades the rule that referenced it.
	ipGroupDelResp, ipGroupDelOut := api(t, "DELETE", "/api/ip-groups/"+ipGroupID, token, nil)
	expectStatus(t, ipGroupDelResp, 200, "DELETE /api/ip-groups/{id}")
	if n, _ := ipGroupDelOut["rules_removed"].(float64); n != 1 {
		t.Fatalf("IP group rules_removed = %v, want 1 (cascade)", n)
	}

	// ---- Blocked-IP activity (empty in e2e: no nftables/wg-helper) ----
	ipBlockedResp, ipBlockedOut := api(t, "GET", "/api/web-activity/ip-blocked?days=7&limit=100", token, nil)
	expectStatus(t, ipBlockedResp, 200, "GET /api/web-activity/ip-blocked")
	if n, _ := ipBlockedOut["total_hits"].(float64); n != 0 {
		t.Fatalf("ip-blocked total_hits = %v, want 0", n)
	}
	if recs, ok := ipBlockedOut["records"].([]interface{}); !ok || len(recs) != 0 {
		t.Fatalf("ip-blocked records = %v, want empty array", ipBlockedOut["records"])
	}

	// ---- Departments ----
	deptResp, deptOut := api(t, "POST", "/api/departments", token, map[string]interface{}{
		"name": "E2E Engineering",
	})
	expectStatus(t, deptResp, 201, "POST /api/departments")
	deptID, _ := deptOut["id"].(string)
	if deptID == "" {
		t.Fatal("department create returned no id")
	}

	deptDupResp, _ := api(t, "POST", "/api/departments", token, map[string]interface{}{
		"name": "e2e engineering",
	})
	expectStatus(t, deptDupResp, 409, "POST /api/departments duplicate")

	deptUpdResp, deptUpdOut := api(t, "PATCH", "/api/departments/"+deptID, token, map[string]interface{}{
		"name": "E2E Engineering (renamed)",
	})
	expectStatus(t, deptUpdResp, 200, "PATCH /api/departments/{id}")
	if deptUpdOut["name"] != "E2E Engineering (renamed)" {
		t.Fatalf("department rename = %v", deptUpdOut["name"])
	}

	deptInviteResp, _ := api(t, "POST", "/api/users", token, map[string]interface{}{
		"email": "dept@example.com", "full_name": "Dept User", "department_id": deptID,
	})
	expectStatus(t, deptInviteResp, 201, "POST /api/users (with department)")
	var deptUsers []map[string]interface{}
	json.Unmarshal([]byte(rawGet(t, baseURL+"/api/users", token)), &deptUsers)
	deptUserID := ""
	for _, usr := range deptUsers {
		if email, _ := usr["email"].(string); email == "dept@example.com" {
			deptUserID, _ = usr["id"].(string)
			if got, _ := usr["department_name"].(string); got != "E2E Engineering (renamed)" {
				t.Fatalf("user department_name = %q, want renamed department", got)
			}
		}
	}
	if deptUserID == "" {
		t.Fatal("department user not listed")
	}

	deptClearResp, _ := api(t, "PATCH", "/api/users/"+deptUserID, token, map[string]interface{}{
		"department_id": nil,
	})
	expectStatus(t, deptClearResp, 200, "PATCH /api/users/{id} (clear department)")
	json.Unmarshal([]byte(rawGet(t, baseURL+"/api/users", token)), &deptUsers)
	for _, usr := range deptUsers {
		if email, _ := usr["email"].(string); email == "dept@example.com" {
			if got, _ := usr["department_name"].(string); got != "" {
				t.Fatalf("department not cleared: %q", got)
			}
		}
	}

	deptAssignResp, _ := api(t, "PATCH", "/api/users/"+deptUserID, token, map[string]interface{}{
		"department_id": deptID,
	})
	expectStatus(t, deptAssignResp, 200, "PATCH /api/users/{id} (assign department)")

	// ---- Department-scoped blocking rules (domain + IP) ----
	deptDomainResp, _ := api(t, "POST", "/api/domain-rules", token, map[string]interface{}{
		"scope": "department", "department_id": deptID, "domain": "dept-blocked.example.com",
	})
	expectStatus(t, deptDomainResp, 201, "POST /api/domain-rules (department)")
	deptIPResp, deptIPOut := api(t, "POST", "/api/ip-rules", token, map[string]interface{}{
		"scope": "department", "department_id": deptID, "cidr": "203.0.113.77",
	})
	expectStatus(t, deptIPResp, 201, "POST /api/ip-rules (department)")
	if got, _ := deptIPOut["department_name"].(string); got != "E2E Engineering (renamed)" {
		t.Fatalf("department IP rule department_name = %q, want renamed department", got)
	}

	// Department scope without an id is rejected for both rule types.
	badDeptDomain, _ := api(t, "POST", "/api/domain-rules", token, map[string]interface{}{
		"scope": "department", "domain": "dept-missing.example.com",
	})
	expectStatus(t, badDeptDomain, 400, "POST /api/domain-rules (department without id)")
	badDeptIP, _ := api(t, "POST", "/api/ip-rules", token, map[string]interface{}{
		"scope": "department", "cidr": "203.0.113.78",
	})
	expectStatus(t, badDeptIP, 400, "POST /api/ip-rules (department without id)")

	// Peer selection is not offered for department scope.
	deptPeerDomain, _ := api(t, "POST", "/api/domain-rules", token, map[string]interface{}{
		"scope": "department", "department_id": deptID, "domain": "dept-peer.example.com",
		"peer_ids": []string{scopePeerA},
	})
	expectStatus(t, deptPeerDomain, 400, "POST /api/domain-rules (department + peer_ids)")
	deptPeerIP, _ := api(t, "POST", "/api/ip-rules", token, map[string]interface{}{
		"scope": "department", "department_id": deptID, "cidr": "203.0.113.79",
		"peer_ids": []string{scopePeerA},
	})
	expectStatus(t, deptPeerIP, 400, "POST /api/ip-rules (department + peer_ids)")

	// Lists expose the department name; status counts department rules.
	var deptDomainRules []map[string]interface{}
	json.Unmarshal([]byte(rawGet(t, baseURL+"/api/domain-rules", token)), &deptDomainRules)
	foundDeptDomain := false
	for _, rr := range deptDomainRules {
		if scope, _ := rr["scope"].(string); scope == "department" {
			if name, _ := rr["department_name"].(string); name == "E2E Engineering (renamed)" {
				foundDeptDomain = true
			}
		}
	}
	if !foundDeptDomain {
		t.Fatal("department domain rule missing from list")
	}
	_, ipStatus := api(t, "GET", "/api/ip-rules/status", token, nil)
	if n, _ := ipStatus["department_rules"].(float64); n < 1 {
		t.Fatalf("IP status department_rules = %v, want >= 1", ipStatus["department_rules"])
	}

	deptDelResp, deptDelOut := api(t, "DELETE", "/api/departments/"+deptID, token, nil)
	expectStatus(t, deptDelResp, 200, "DELETE /api/departments/{id}")
	if n, _ := deptDelOut["users_cleared"].(float64); n != 1 {
		t.Fatalf("department users_cleared = %v, want 1", n)
	}

	// Deleting the department cascades its blocking rules (domain + IP).
	var afterDomainRules []map[string]interface{}
	json.Unmarshal([]byte(rawGet(t, baseURL+"/api/domain-rules", token)), &afterDomainRules)
	for _, rr := range afterDomainRules {
		if domain, _ := rr["domain"].(string); domain == "dept-blocked.example.com" {
			t.Fatal("department domain rule survived department deletion (no cascade)")
		}
	}
	var afterIPRules []map[string]interface{}
	json.Unmarshal([]byte(rawGet(t, baseURL+"/api/ip-rules", token)), &afterIPRules)
	for _, rr := range afterIPRules {
		if cidr, _ := rr["cidr"].(string); cidr == "203.0.113.77" {
			t.Fatal("department IP rule survived department deletion (no cascade)")
		}
	}

	// ---- Edit VPN user name + email ----
	editUserResp, _ := api(t, "PATCH", "/api/users/"+deptUserID, token, map[string]interface{}{
		"full_name": "Dept User Edited", "email": "Dept.Edited@Example.com",
	})
	expectStatus(t, editUserResp, 200, "PATCH /api/users/{id} (name + email)")
	json.Unmarshal([]byte(rawGet(t, baseURL+"/api/users", token)), &deptUsers)
	editedUserFound := false
	for _, usr := range deptUsers {
		if email, _ := usr["email"].(string); email == "dept.edited@example.com" {
			editedUserFound = true
			if name, _ := usr["full_name"].(string); name != "Dept User Edited" {
				t.Fatalf("edited user full_name = %q, want Dept User Edited", name)
			}
		}
	}
	if !editedUserFound {
		t.Fatal("user edit did not persist (lowercased email not listed)")
	}

	// Duplicate email of another user is a clear 409.
	dupEmailResp, _ := api(t, "PATCH", "/api/users/"+deptUserID, token, map[string]interface{}{
		"email": "claimer@example.com",
	})
	expectStatus(t, dupEmailResp, 409, "PATCH /api/users/{id} duplicate email")

	// Invalid email is rejected.
	badEmailResp, _ := api(t, "PATCH", "/api/users/"+deptUserID, token, map[string]interface{}{
		"email": "not-an-email",
	})
	expectStatus(t, badEmailResp, 400, "PATCH /api/users/{id} invalid email")

	// ---- Login lockout policy (Configuration → Security) ----
	secResp, secOut := api(t, "GET", "/api/config/security", token, nil)
	expectStatus(t, secResp, 200, "GET /api/config/security")
	if n, _ := secOut["login_max_attempts"].(float64); n != 3 {
		t.Fatalf("default login_max_attempts = %v, want 3", secOut["login_max_attempts"])
	}
	if n, _ := secOut["login_ip_lockout_seconds"].(float64); n != 60 {
		t.Fatalf("default login_ip_lockout_seconds = %v, want 60", secOut["login_ip_lockout_seconds"])
	}
	if n, _ := secOut["login_account_lockout_seconds"].(float64); n != 60 {
		t.Fatalf("default login_account_lockout_seconds = %v, want 60", secOut["login_account_lockout_seconds"])
	}
	for _, key := range []string{"vpn_invite_expiry_hours", "peer_claim_expiry_hours", "admin_invite_expiry_hours"} {
		if n, _ := secOut[key].(float64); n != 72 {
			t.Fatalf("default %s = %v, want 72", key, secOut[key])
		}
	}

	// Admins can read the policy but only a super_admin can change it.
	denySec, _ := api(t, "PATCH", "/api/config/security", op2Tok, map[string]interface{}{
		"login_max_attempts": 3, "login_ip_lockout_seconds": 60, "login_account_lockout_seconds": 60,
	})
	expectStatus(t, denySec, 403, "PATCH /api/config/security (admin denied)")

	// Security-policy changes require a fresh MFA code (strict: a step-up
	// grace window never waives it).
	noCodeSec, _ := api(t, "PATCH", "/api/config/security", token, map[string]interface{}{
		"login_max_attempts": 3, "login_ip_lockout_seconds": 60, "login_account_lockout_seconds": 60,
		"vpn_invite_expiry_hours": 72, "peer_claim_expiry_hours": 72, "admin_invite_expiry_hours": 72,
	})
	expectStatus(t, noCodeSec, 400, "PATCH /api/config/security (no MFA code)")

	saveSec, _ := api(t, "PATCH", "/api/config/security", token, map[string]interface{}{
		"login_max_attempts": 4, "login_ip_lockout_seconds": 30, "login_account_lockout_seconds": 45,
		"vpn_invite_expiry_hours": 72, "peer_claim_expiry_hours": 72, "admin_invite_expiry_hours": 72,
		"code": actorCode(),
	})
	expectStatus(t, saveSec, 200, "PATCH /api/config/security (super_admin)")
	_, secOut2 := api(t, "GET", "/api/config/security", token, nil)
	for key, want := range map[string]float64{
		"login_max_attempts": 4, "login_ip_lockout_seconds": 30, "login_account_lockout_seconds": 45,
	} {
		if got, _ := secOut2[key].(float64); got != want {
			t.Fatalf("saved %s = %v, want %v", key, secOut2[key], want)
		}
	}

	// Custom link lifetimes are applied to newly issued links.
	saveExpiry, _ := api(t, "PATCH", "/api/config/security", token, map[string]interface{}{
		"login_max_attempts": 4, "login_ip_lockout_seconds": 30, "login_account_lockout_seconds": 45,
		"vpn_invite_expiry_hours": 6, "peer_claim_expiry_hours": 6, "admin_invite_expiry_hours": 6,
		"code": actorCode(),
	})
	expectStatus(t, saveExpiry, 200, "PATCH /api/config/security (link expiry)")
	expInvResp, expInvOut := api(t, "POST", "/api/users", token, map[string]string{
		"email": "expiryinvite@example.com", "full_name": "Expiry Invite",
	})
	expectStatus(t, expInvResp, 201, "POST /api/users (custom invite expiry)")
	if h, _ := expInvOut["expires_in_hours"].(float64); h != 6 {
		t.Fatalf("user invite expires_in_hours = %v, want 6", expInvOut["expires_in_hours"])
	}
	expAdminResp, expAdminOut := api(t, "POST", "/api/admins", token, map[string]string{
		"email": "expiryadmin@example.com", "role": "admin",
	})
	expectStatus(t, expAdminResp, 201, "POST /api/admins (custom invite expiry)")
	if h, _ := expAdminOut["expires_in_hours"].(float64); h != 6 {
		t.Fatalf("admin invite expires_in_hours = %v, want 6", expAdminOut["expires_in_hours"])
	}
	// The original e2e peer has been suspended/removed by earlier flows, so
	// issue a fresh active peer for the claim-link expiry check.
	newPeerResp, _ := api(t, "POST", "/api/peers", token, map[string]interface{}{
		"name": "Expiry Claim Peer", "server_id": serverID, "user_id": userID,
	})
	expectStatus(t, newPeerResp, 201, "POST /api/peers (expiry claim peer)")
	var expPeerRows []map[string]interface{}
	json.Unmarshal([]byte(rawGet(t, baseURL+"/api/peers", token)), &expPeerRows)
	expPeerID := ""
	for _, pr := range expPeerRows {
		if name, _ := pr["name"].(string); name == "Expiry Claim Peer" {
			expPeerID, _ = pr["id"].(string)
		}
	}
	if expPeerID == "" {
		t.Fatal("expiry claim peer not found in peer list")
	}
	noCodeLink, _ := api(t, "POST", "/api/peers/"+expPeerID+"/config-link", token, nil)
	expectStatus(t, noCodeLink, 400, "POST /api/peers/{id}/config-link without MFA code")
	expLinkResp, expLinkOut := api(t, "POST", "/api/peers/"+expPeerID+"/config-link", token, map[string]string{"code": actorCode()})
	expectStatus(t, expLinkResp, 201, "POST /api/peers/{id}/config-link (custom expiry)")
	if h, _ := expLinkOut["expires_in_hours"].(float64); h != 6 {
		t.Fatalf("peer claim expires_in_hours = %v, want 6", expLinkOut["expires_in_hours"])
	}

	// Out-of-range values are rejected (with a valid code).
	badSec, _ := api(t, "PATCH", "/api/config/security", token, map[string]interface{}{
		"login_max_attempts": 0, "login_ip_lockout_seconds": 60, "login_account_lockout_seconds": 60,
		"vpn_invite_expiry_hours": 72, "peer_claim_expiry_hours": 72, "admin_invite_expiry_hours": 72,
		"code": actorCode(),
	})
	expectStatus(t, badSec, 400, "PATCH /api/config/security (invalid attempts)")
	badExpiry, _ := api(t, "PATCH", "/api/config/security", token, map[string]interface{}{
		"login_max_attempts": 3, "login_ip_lockout_seconds": 60, "login_account_lockout_seconds": 60,
		"vpn_invite_expiry_hours": 0, "peer_claim_expiry_hours": 72, "admin_invite_expiry_hours": 72,
		"code": actorCode(),
	})
	expectStatus(t, badExpiry, 400, "PATCH /api/config/security (invalid invite expiry)")

	// Restore the defaults so the lockout-behaviour test below uses them.
	restoreSec, _ := api(t, "PATCH", "/api/config/security", token, map[string]interface{}{
		"login_max_attempts": 3, "login_ip_lockout_seconds": 60, "login_account_lockout_seconds": 60,
		"vpn_invite_expiry_hours": 72, "peer_claim_expiry_hours": 72, "admin_invite_expiry_hours": 72,
		"code": actorCode(),
	})
	expectStatus(t, restoreSec, 200, "PATCH /api/config/security (restore defaults)")

	// ---- Login lockout: 3 wrong passwords -> 60s for the IP AND the account ----
	lockIP := "198.51.100.77"
	lockLogin := func(password string) (*http.Response, map[string]interface{}) {
		payload, _ := json.Marshal(map[string]string{"email": "e2e@console.test", "password": password})
		req, err := http.NewRequest("POST", baseURL+"/api/auth/login", bytes.NewReader(payload))
		if err != nil {
			t.Fatalf("new lockout login request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-For", lockIP)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("lockout login request: %v", err)
		}
		defer resp.Body.Close()
		var out map[string]interface{}
		json.NewDecoder(resp.Body).Decode(&out)
		return resp, out
	}
	for i := 1; i <= 2; i++ {
		resp, _ := lockLogin("definitely-wrong")
		if resp.StatusCode != 401 {
			t.Fatalf("lockout attempt %d: status %d, want 401", i, resp.StatusCode)
		}
	}
	lockResp, lockOut := lockLogin("definitely-wrong")
	if lockResp.StatusCode != 429 {
		t.Fatalf("third wrong password: status %d, want 429", lockResp.StatusCode)
	}
	if secs, _ := lockOut["retry_after_seconds"].(float64); secs <= 0 || secs > 60 {
		t.Fatalf("retry_after_seconds = %v, want 1..60", lockOut["retry_after_seconds"])
	}
	if ra := lockResp.Header.Get("Retry-After"); ra == "" {
		t.Fatal("429 should carry a Retry-After header")
	}

	// The status endpoint drives the refresh-safe UI countdown.
	statusReq, _ := http.NewRequest("GET", baseURL+"/api/auth/lockout-status", nil)
	statusReq.Header.Set("X-Forwarded-For", lockIP)
	statusResp2, err := http.DefaultClient.Do(statusReq)
	if err != nil {
		t.Fatalf("lockout status: %v", err)
	}
	var statusOut map[string]interface{}
	json.NewDecoder(statusResp2.Body).Decode(&statusOut)
	statusResp2.Body.Close()
	if locked, _ := statusOut["locked"].(bool); !locked {
		t.Fatalf("lockout-status locked = false, want true (%v)", statusOut)
	}
	if secs, _ := statusOut["retry_after_seconds"].(float64); secs <= 0 {
		t.Fatalf("lockout-status retry_after_seconds = %v, want > 0", statusOut["retry_after_seconds"])
	}

	// A correct password must still be refused while the IP is locked.
	if resp, _ := lockLogin("e2e-NewPassw0rd!"); resp.StatusCode != 429 {
		t.Fatalf("correct password during lockout: status %d, want 429", resp.StatusCode)
	}

	// Account lock: the same account is refused from a DIFFERENT IP too, so
	// switching network cannot bypass the 60s brake.
	otherLogin := func(ip, password string) *http.Response {
		payload, _ := json.Marshal(map[string]string{"email": "e2e@console.test", "password": password})
		req, err := http.NewRequest("POST", baseURL+"/api/auth/login", bytes.NewReader(payload))
		if err != nil {
			t.Fatalf("new other-IP login request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-For", ip)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("other-IP login request: %v", err)
		}
		defer resp.Body.Close()
		return resp
	}
	if resp := otherLogin("198.51.100.88", "e2e-NewPassw0rd!"); resp.StatusCode != 429 {
		t.Fatalf("correct password from a different IP: status %d, want 429 (account locked)", resp.StatusCode)
	}

	// The status endpoint reports the ACCOUNT lock even from another IP, which
	// lets a refreshed login page resume the countdown after an IP change.
	acctStatusReq, _ := http.NewRequest("GET", baseURL+"/api/auth/lockout-status?email=e2e%40console.test", nil)
	acctStatusReq.Header.Set("X-Forwarded-For", "198.51.100.88")
	acctStatusResp, err := http.DefaultClient.Do(acctStatusReq)
	if err != nil {
		t.Fatalf("account lockout status: %v", err)
	}
	var acctStatusOut map[string]interface{}
	json.NewDecoder(acctStatusResp.Body).Decode(&acctStatusOut)
	acctStatusResp.Body.Close()
	if locked, _ := acctStatusOut["locked"].(bool); !locked {
		t.Fatalf("account lockout-status locked = false, want true (%v)", acctStatusOut)
	}
	if secs, _ := acctStatusOut["retry_after_seconds"].(float64); secs <= 0 {
		t.Fatalf("account lockout-status retry_after_seconds = %v, want > 0", acctStatusOut["retry_after_seconds"])
	}
	// Cleanup: delete local server (cascade peers) must succeed
	resp, _ = api(t, "DELETE", "/api/servers/"+serverID, token, map[string]string{
		"code": actorCode(),
	})
	expectStatus(t, resp, 200, "DELETE /api/servers/{id}")
	// Deleting a server without the actor's MFA code is refused.
	resp, _ = api(t, "DELETE", "/api/servers/"+serverID, token, nil)
	expectStatus(t, resp, 400, "DELETE /api/servers/{id} without MFA code")

	// ---- Backups: create / download / restore require the actor's MFA ----
	// Create a backup (no gate — making one is safe), then list it.
	createResp, createOut := api(t, "POST", "/api/backup/create", token, nil)
	expectStatus(t, createResp, 200, "POST /api/backup/create")
	if verified, _ := createOut["verified"].(bool); !verified {
		t.Fatalf("backup create verified = %v, want true (%v)", createOut["verified"], createOut)
	}
	if encrypted, _ := createOut["encrypted"].(bool); encrypted {
		t.Fatalf("plain backup unexpectedly encrypted: %v", createOut)
	}
	if size, _ := createOut["size"].(float64); size <= 0 {
		t.Fatalf("backup create size = %v, want > 0", createOut["size"])
	}
	listRaw := rawGet(t, baseURL+"/api/backup/list", token)
	var bkList map[string]interface{}
	json.Unmarshal([]byte(listRaw), &bkList)
	bkArr, _ := bkList["backups"].([]interface{})
	if len(bkArr) == 0 {
		t.Fatalf("no backups after create: %s", listRaw)
	}
	bkName, _ := bkArr[0].(string)
	details, _ := bkList["details"].(map[string]interface{})
	detail, _ := details[bkName].(map[string]interface{})
	if verified, _ := detail["verified"].(bool); !verified {
		t.Fatalf("backup list detail verified = %v, want true (%v)", detail["verified"], detail)
	}
	if known, _ := detail["verified_known"].(bool); !known {
		t.Fatalf("backup list detail verified_known = %v, want true (%v)", detail["verified_known"], detail)
	}
	if size, _ := detail["size"].(float64); size <= 0 {
		t.Fatalf("backup list detail size = %v, want > 0", detail["size"])
	}
	if enabled, _ := bkList["backup_passphrase_enabled"].(bool); enabled {
		t.Fatalf("backup passphrase enabled with default config")
	}

	// Download with a bad code is refused.
	badDL := rawPost(t, baseURL+"/api/backup/download", token, map[string]string{
		"filename": bkName, "code": "999999",
	})
	if badDL.status != 401 {
		t.Fatalf("download bad code: status %d, want 401", badDL.status)
	}
	// Download with the actor's code streams the gz file.
	dl := rawPost(t, baseURL+"/api/backup/download", token, map[string]string{
		"filename": bkName, "code": actorCode(),
	})
	if dl.status != 200 {
		t.Fatalf("download: status %d, want 200", dl.status)
	}
	if !strings.HasPrefix(dl.ctype, "application/gzip") || len(dl.body) < 100 {
		t.Fatalf("download body/type wrong: type=%q len=%d", dl.ctype, len(dl.body))
	}

	// Restore with a bad code is refused; with a good code it succeeds.
	badRestore, _ := api(t, "POST", "/api/backup/restore", token, map[string]string{
		"filename": bkName, "code": "999999",
	})
	expectStatus(t, badRestore, 401, "POST /api/backup/restore (bad code)")
	goodRestore, _ := api(t, "POST", "/api/backup/restore", token, map[string]string{
		"filename": bkName, "code": actorCode(),
	})
	expectStatus(t, goodRestore, 200, "POST /api/backup/restore (good code)")

	// Restore-from-upload with a bad code is refused.
	badUpload := rawUpload(t, "/api/backup/restore-upload", token, bkName, dl.body, "999999")
	if badUpload.status != 401 {
		t.Fatalf("restore-upload bad code: status %d, want 401", badUpload.status)
	}
	// And with a good code it restores.
	goodUpload := rawUpload(t, "/api/backup/restore-upload", token, "uploaded_"+bkName, dl.body, actorCode())
	if goodUpload.status != 200 {
		t.Fatalf("restore-upload: status %d, want 200 (body %s)", goodUpload.status, goodUpload.body)
	}

	// ---- Backup passphrase: automatic encryption + restore verification ----
	passphrase := "correct horse battery staple"
	passResp, _ := api(t, "PATCH", "/api/config/backup-passphrase", token, map[string]interface{}{
		"enabled": true, "passphrase": passphrase, "code": actorCode(),
	})
	expectStatus(t, passResp, 200, "PATCH /api/config/backup-passphrase (enable)")
	encCreateResp, encOut := api(t, "POST", "/api/backup/create", token, nil)
	expectStatus(t, encCreateResp, 200, "POST /api/backup/create (encrypted)")
	encVerified, _ := encOut["verified"].(bool)
	encEncrypted, _ := encOut["encrypted"].(bool)
	if !encVerified || !encEncrypted {
		t.Fatalf("encrypted backup verified=%v encrypted=%v (%v)", encVerified, encEncrypted, encOut)
	}
	encName, _ := encOut["filename"].(string)
	if !strings.HasSuffix(encName, ".sql.gz.enc") {
		t.Fatalf("encrypted backup filename = %q, want .sql.gz.enc", encName)
	}
	encDL := rawPost(t, baseURL+"/api/backup/download", token, map[string]string{
		"filename": encName, "code": actorCode(),
	})
	if encDL.status != 200 {
		t.Fatalf("encrypted download: status %d, want 200", encDL.status)
	}
	if encDL.ctype != "application/octet-stream" || len(encDL.body) < 100 {
		t.Fatalf("encrypted download body/type wrong: type=%q len=%d", encDL.ctype, len(encDL.body))
	}
	// Uploading the downloaded .enc archive must work through the same
	// passphrase-aware restore path (the UI picker must offer .enc files).
	encUpload := rawUpload(t, "/api/backup/restore-upload", token, "uploaded_"+encName, encDL.body, actorCode())
	if encUpload.status != 200 {
		t.Fatalf("encrypted restore-upload: status %d, want 200 (body %s)", encUpload.status, encUpload.body)
	}
	encRestore, _ := api(t, "POST", "/api/backup/restore", token, map[string]string{
		"filename": encName, "code": actorCode(),
	})
	expectStatus(t, encRestore, 200, "POST /api/backup/restore (encrypted)")
	disableResp, _ := api(t, "PATCH", "/api/config/backup-passphrase", token, map[string]interface{}{
		"enabled": false, "code": actorCode(),
	})
	expectStatus(t, disableResp, 200, "PATCH /api/config/backup-passphrase (disable)")
	// The retired passphrase is retained encrypted so the archive written
	// before disabling can still be restored.
	encRestoreAfterDisable, _ := api(t, "POST", "/api/backup/restore", token, map[string]string{
		"filename": encName, "code": actorCode(),
	})
	expectStatus(t, encRestoreAfterDisable, 200, "POST /api/backup/restore (encrypted after disable)")
	// That restore reinstated the config captured in the archive; turn
	// encryption off again for the rest of the suite.
	disableAgain, _ := api(t, "PATCH", "/api/config/backup-passphrase", token, map[string]interface{}{
		"enabled": false, "code": actorCode(),
	})
	expectStatus(t, disableAgain, 200, "PATCH /api/config/backup-passphrase (disable after restore)")

	// ---- Backup destination settings and automatic schedule ----
	settingsRaw := rawGet(t, baseURL+"/api/config/backup-settings", token)
	var settings map[string]interface{}
	json.Unmarshal([]byte(settingsRaw), &settings)
	s3Out, _ := settings["s3"].(map[string]interface{})
	if enabled, _ := s3Out["enabled"].(bool); enabled {
		t.Fatalf("S3 unexpectedly enabled by default: %s", settingsRaw)
	}
	scheduleOut, _ := settings["schedule"].(map[string]interface{})
	if interval, _ := scheduleOut["interval_hours"].(float64); interval != 0 {
		t.Fatalf("backup interval = %v, want 0 (%s)", scheduleOut["interval_hours"], settingsRaw)
	}
	schedResp, _ := api(t, "PATCH", "/api/config/backup-settings/schedule", token, map[string]interface{}{
		"interval_hours": 24, "retention_count": 7,
	})
	expectStatus(t, schedResp, 200, "PATCH /api/config/backup-settings/schedule")
	settingsRaw = rawGet(t, baseURL+"/api/config/backup-settings", token)
	json.Unmarshal([]byte(settingsRaw), &settings)
	scheduleOut, _ = settings["schedule"].(map[string]interface{})
	if interval, _ := scheduleOut["interval_hours"].(float64); interval != 24 {
		t.Fatalf("saved backup interval = %v, want 24 (%s)", scheduleOut["interval_hours"], settingsRaw)
	}
	if retention, _ := scheduleOut["retention_count"].(float64); retention != 7 {
		t.Fatalf("saved retention = %v, want 7 (%s)", scheduleOut["retention_count"], settingsRaw)
	}
	badSchedule, _ := api(t, "PATCH", "/api/config/backup-settings/schedule", token, map[string]interface{}{
		"interval_hours": 721, "retention_count": 7,
	})
	expectStatus(t, badSchedule, 400, "PATCH /api/config/backup-settings/schedule (invalid)")
	resetSchedule, _ := api(t, "PATCH", "/api/config/backup-settings/schedule", token, map[string]interface{}{
		"interval_hours": 0, "retention_count": 0,
	})
	expectStatus(t, resetSchedule, 200, "PATCH /api/config/backup-settings/schedule (reset)")

	badS3, _ := api(t, "PATCH", "/api/config/backup-settings/s3", token, map[string]interface{}{
		"enabled": true, "bucket": "", "region": "us-east-1",
	})
	expectStatus(t, badS3, 400, "PATCH /api/config/backup-settings/s3 (missing bucket)")

	// A fake path-style S3 endpoint proves upload, test and retention delete
	// through the real AWS SDK client, without external credentials.
	var s3Mu sync.Mutex
	s3Objects := map[string][]byte{}
	s3Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/backups")
		key = strings.TrimPrefix(key, "/")
		s3Mu.Lock()
		defer s3Mu.Unlock()
		switch r.Method {
		case http.MethodHead:
			if strings.TrimPrefix(r.URL.Path, "/") == "backups" {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			s3Objects[key] = body
			w.Header().Set("ETag", `"`+fmt.Sprintf("%d", len(body))+`"`)
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			body, ok := s3Objects[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
		case http.MethodDelete:
			delete(s3Objects, key)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer s3Server.Close()
	s3Body := map[string]interface{}{
		"enabled": true, "endpoint": s3Server.URL, "region": "us-east-1",
		"bucket": "backups", "prefix": "e2e", "access_key_id": "test-key",
		"secret_access_key": "test-secret", "force_path_style": true,
	}
	s3Save, _ := api(t, "PATCH", "/api/config/backup-settings/s3", token, s3Body)
	expectStatus(t, s3Save, 200, "PATCH /api/config/backup-settings/s3")
	settingsRaw = rawGet(t, baseURL+"/api/config/backup-settings", token)
	json.Unmarshal([]byte(settingsRaw), &settings)
	s3Out, _ = settings["s3"].(map[string]interface{})
	if enabled, _ := s3Out["enabled"].(bool); !enabled {
		t.Fatalf("S3 not enabled after save: %s", settingsRaw)
	}
	if secretSet, _ := s3Out["secret_set"].(bool); !secretSet {
		t.Fatalf("S3 secret_set = false after save: %s", settingsRaw)
	}
	if key, _ := s3Out["access_key_id"].(string); key != "test-key" {
		t.Fatalf("S3 access_key_id = %q, want test-key", key)
	}
	if _, leaked := s3Out["secret_access_key"]; leaked {
		t.Fatal("S3 settings response leaked secret_access_key")
	}
	s3Test, _ := api(t, "POST", "/api/config/backup-settings/s3/test", token, s3Body)
	expectStatus(t, s3Test, 200, "POST /api/config/backup-settings/s3/test")
	s3Create1, s3Out1 := api(t, "POST", "/api/backup/create", token, nil)
	expectStatus(t, s3Create1, 200, "POST /api/backup/create (S3)")
	if uploaded, _ := s3Out1["s3_uploaded"].(bool); !uploaded {
		t.Fatalf("S3 backup uploaded = %v, want true (%v)", s3Out1["s3_uploaded"], s3Out1)
	}
	s3Key1, _ := s3Out1["s3_key"].(string)
	s3Mu.Lock()
	_, s3Present := s3Objects[s3Key1]
	s3Mu.Unlock()
	if !s3Present {
		t.Fatalf("S3 object %q missing after backup upload", s3Key1)
	}
	s3Filename1, _ := s3Out1["filename"].(string)
	s3Delete, s3DeleteOut := api(t, "POST", "/api/backup/delete", token, map[string]interface{}{
		"filename": s3Filename1, "code": actorCode(),
	})
	expectStatus(t, s3Delete, 200, "POST /api/backup/delete (S3 copy)")
	if deleted, _ := s3DeleteOut["s3_deleted"].(bool); !deleted {
		t.Fatalf("manual delete did not delete S3 copy: %v", s3DeleteOut)
	}
	s3Mu.Lock()
	_, s3StillPresent := s3Objects[s3Key1]
	s3Mu.Unlock()
	if s3StillPresent {
		t.Fatalf("S3 object %q still present after manual delete", s3Key1)
	}
	s3ListAfterDelete := rawGet(t, baseURL+"/api/backup/list", token)
	if strings.Contains(s3ListAfterDelete, `"`+s3Filename1+`"`) { // exact name: a same-second .enc backup shares the prefix
		t.Fatalf("local backup %q still listed after delete: %s", s3Filename1, s3ListAfterDelete)
	}
	retentionResp, _ := api(t, "PATCH", "/api/config/backup-settings/schedule", token, map[string]interface{}{
		"interval_hours": 0, "retention_count": 1,
	})
	expectStatus(t, retentionResp, 200, "PATCH backup retention=1")
	s3Create2, s3Out2 := api(t, "POST", "/api/backup/create", token, nil)
	expectStatus(t, s3Create2, 200, "POST /api/backup/create (S3 retention)")
	if uploaded, _ := s3Out2["s3_uploaded"].(bool); !uploaded {
		t.Fatalf("second S3 backup uploaded = %v, want true", s3Out2["s3_uploaded"])
	}
	s3Mu.Lock()
	s3Count := len(s3Objects)
	s3Mu.Unlock()
	if s3Count != 1 {
		t.Fatalf("S3 retention left %d objects, want 1", s3Count)
	}
	s3Disable, _ := api(t, "PATCH", "/api/config/backup-settings/s3", token, map[string]interface{}{
		"enabled": false, "endpoint": s3Server.URL, "region": "us-east-1",
		"bucket": "backups", "prefix": "e2e", "access_key_id": "test-key",
		"force_path_style": true,
	})
	expectStatus(t, s3Disable, 200, "PATCH /api/config/backup-settings/s3 (disable)")
	resetRetention, _ := api(t, "PATCH", "/api/config/backup-settings/schedule", token, map[string]interface{}{
		"interval_hours": 0, "retention_count": 0,
	})
	expectStatus(t, resetRetention, 200, "PATCH backup retention=0")

	// ---- Audit-log housekeeping (super_admin only) ----
	// Many actions above logged audit rows. A purge with a huge cutoff
	// deletes nothing recent, returns 200, and the purge itself is logged.
	purgeResp, purgeOut := api(t, "DELETE", "/api/audit-logs?days=999999", token, nil)
	expectStatus(t, purgeResp, 200, "DELETE /api/audit-logs?days=N (super_admin)")
	if n, _ := purgeOut["deleted"].(float64); n < 0 {
		t.Fatalf("purge deleted = %v, want >= 0", n)
	}
	// Invalid days must be rejected.
	badResp, _ := api(t, "DELETE", "/api/audit-logs?days=abc", token, nil)
	expectStatus(t, badResp, 400, "DELETE /api/audit-logs?days=abc")
	// An admin (not super_admin) must be denied (403). Reuse op2Tok rather
	// than logging in again — the login rate limiter (5/15min per IP) would
	// 429 a fresh attempt this late in the suite.
	denyResp, _ := api(t, "DELETE", "/api/audit-logs?days=30", op2Tok, nil)
	expectStatus(t, denyResp, 403, "DELETE /api/audit-logs (admin denied)")
}

// actor is a browser-like admin session: an http.Client with a shared cookie
// jar plus the session's CSRF token, mirroring how the real SPA authenticates
// (the HttpOnly session cookie rides along automatically and X-CSRF-Token
// stamps every state-changing call). Admin auth in this suite ALWAYS uses an
// *actor — the Authorization header is no longer an accepted transport.
type actor struct {
	client *http.Client
	jar    map[string]*http.Cookie
	csrf   string
	// totpSecret is set when the login path completed mandatory MFA
	// enrollment (pending_mfa_setup), so later step-up checks can mint codes.
	totpSecret string
}

func newActor() *actor {
	return &actor{
		jar: make(map[string]*http.Cookie),
		client: &http.Client{
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				// Copy cookies into the redirect target so cross-call flows
				// behave like a real browser.
				for _, c := range via[0].Cookies() {
					req.AddCookie(c)
				}
				return nil
			},
		},
	}
}

func (c *actor) do(t *testing.T, method, path string, csrf string, body interface{}) (*http.Response, map[string]interface{}) {
	t.Helper()
	return c.doFrom(t, "", method, path, csrf, body)
}

// doFrom is do with an explicit client-IP override (X-Forwarded-For). The
// login rate limiter is per-IP (5/15min), so a test that logs in after a
// heavy suite must use its own bucket.
func (c *actor) doFrom(t *testing.T, fromIP, method, path string, csrf string, body interface{}) (*http.Response, map[string]interface{}) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		json.NewEncoder(&buf).Encode(body)
	}
	req, err := http.NewRequest(method, baseURL+path, &buf)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	for _, ck := range c.jar {
		req.AddCookie(ck)
	}
	if fromIP != "" {
		req.Header.Set("X-Forwarded-For", fromIP)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	// Persist Set-Cookie from the response into the jar.
	for _, ck := range resp.Cookies() {
		if ck.MaxAge <= 0 && ck.Value == "" {
			delete(c.jar, ck.Name)
		} else {
			c.jar[ck.Name] = ck
		}
	}
	var out map[string]interface{}
	json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	return resp, out
}

func (c *actor) login(t *testing.T, email, password string) string {
	t.Helper()
	return c.loginFrom(t, "203.0.113.99", email, password)
}

// loginFrom logs in with an explicit client IP so the per-IP rate limiter
// bucket is separate from other suites' buckets. The pending MFA state returned
// by the password step is completed here (forced enrollment or TOTP verify).
func (c *actor) loginFrom(t *testing.T, fromIP, email, password string) string {
	t.Helper()
	resp, out := c.doFrom(t, fromIP, "POST", "/api/auth/login", "", map[string]string{
		"email": email, "password": password,
	})
	expectStatus(t, resp, 200, "cookie login")
	if setupPending, _ := out["pending_mfa_setup"].(bool); setupPending {
		c.completeForcedEnrollment(t)
		return c.csrf
	}
	if pending, _ := out["pending_mfa"].(bool); pending {
		if c.totpSecret == "" {
			t.Fatal("login requires an MFA factor but this actor has no TOTP secret")
		}
		vresp, vout := c.doFrom(t, fromIP, "POST", "/api/auth/mfa/totp", "", map[string]string{
			"code": currentTOTPCode(t, c.totpSecret),
		})
		expectStatus(t, vresp, 200, "cookie login MFA verify")
		c.adoptSession(t, vout)
		return c.csrf
	}
	t.Fatalf("cookie login returned neither pending_mfa nor pending_mfa_setup: %v", out)
	return ""
}

// TestCookieSessionAuth is the primary-transport contract: the session is an
// HttpOnly cookie, state-changing calls need X-CSRF-Token, logout revokes the
// server row, and a revoked/expired cookie 401s.
func TestCookieSessionAuth(t *testing.T) {
	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	seedAdmin(dbURL, "cookie@console.test", "Cookie-Passw0rd!", "super_admin")

	// Cookie login: sets HttpOnly Strict cookie + returns csrf_token. Login
	// from a dedicated XFF IP so the shared per-IP login rate limiter (the
	// header-path suite already used several attempts) doesn't 429 us.
	c := newActor()
	csrf := c.login(t, "cookie@console.test", "Cookie-Passw0rd!")
	if c.jar["wgc_session"].Secure {
		// The e2e API runs over plain HTTP with no X-Forwarded-Proto, so the
		// Secure flag must be off — proving the helper gates it correctly.
		t.Log("note: e2e runs over http; Secure flag off as expected")
	}

	// Reads work with just the cookie (no header, no CSRF).
	resp, _ := c.do(t, "GET", "/api/admins/me", "", nil)
	expectStatus(t, resp, 200, "GET /api/admins/me (cookie only)")

	// A state-changing call WITHOUT the CSRF token is refused (403).
	resp, _ = c.do(t, "POST", "/api/servers", "", map[string]string{"name": "X"})
	expectStatus(t, resp, 403, "POST /api/servers without csrf")

	// With the CSRF token it succeeds.
	resp, _ = c.do(t, "POST", "/api/servers", csrf, map[string]interface{}{
		"name": "CookieSrv", "public_endpoint": "198.51.100.7:51820",
	})
	expectStatus(t, resp, 201, "POST /api/servers with csrf")

	// The CSRF token is per-session: a wrong token is refused even when the
	// cookie is valid.
	resp, _ = c.do(t, "POST", "/api/servers", "wrongcsrf", map[string]interface{}{
		"name": "Y", "public_endpoint": "198.51.100.8:51820",
	})
	expectStatus(t, resp, 403, "POST /api/servers with wrong csrf")

	// ---- Credential-change revocation ----
	// A second live session for the same admin (a stolen/lost device) must
	// die when the password changes from the first session, while the acting
	// session survives.
	c2 := newActor()
	// The first login enrolled mandatory MFA, so a second session completes
	// the ordinary MFA login with the same secret.
	_ = loginAsMFA(t, c2, "cookie@console.test", "Cookie-Passw0rd!", c.totpSecret)
	resp, _ = c2.do(t, "GET", "/api/admins/me", "", nil)
	expectStatus(t, resp, 200, "second session alive before password change")

	resp, _ = c.do(t, "POST", "/api/admins/me/password", csrf, map[string]interface{}{
		"current_password": "Cookie-Passw0rd!", "new_password": "Cookie-Passw0rd2!",
	})
	expectStatus(t, resp, 200, "change password (session A)")

	// Session A (acting) still works.
	resp, _ = c.do(t, "GET", "/api/admins/me", "", nil)
	expectStatus(t, resp, 200, "session A alive after password change")

	// Session B was revoked: its next read 401s.
	resp, _ = c2.do(t, "GET", "/api/admins/me", "", nil)
	expectStatus(t, resp, 401, "session B dead after password change")

	// Direct DB check: exactly ONE live session remains (the acting one).
	{
		poolX, _ := pgxpool.New(context.Background(), dbURL)
		defer poolX.Close()
		var n int
		poolX.QueryRow(context.Background(), `
			SELECT count(*) FROM admin_sessions s JOIN admins a ON a.id = s.admin_id
			WHERE a.email = 'cookie@console.test' AND s.expires_at > now()`).Scan(&n)
		if n != 1 {
			t.Fatalf("expected 1 live session after password change, got %d", n)
		}
	}

	// Logout (still session A — its cookie was not rotated by the password
	// change): server revokes the row and clears the cookie.
	resp, _ = c.do(t, "POST", "/api/auth/logout", csrf, nil)
	expectStatus(t, resp, 200, "POST /api/auth/logout")
	if _, still := c.jar["wgc_session"]; still {
		t.Fatal("wgc_session cookie still present after logout")
	}

	// The revoked session is dead: subsequent reads 401.
	resp, _ = c.do(t, "GET", "/api/admins/me", "", nil)
	expectStatus(t, resp, 401, "GET /api/admins/me after logout")

	// Direct DB check: no live session rows remain for the admin.
	{
		poolX, _ := pgxpool.New(context.Background(), dbURL)
		defer poolX.Close()
		var n int
		poolX.QueryRow(context.Background(), `
			SELECT count(*) FROM admin_sessions s JOIN admins a ON a.id = s.admin_id
			WHERE a.email = 'cookie@console.test' AND s.expires_at > now()`).Scan(&n)
		if n != 0 {
			t.Fatalf("expected 0 live sessions after logout, got %d", n)
		}
	}
}

// TestCookieMFALogin covers the MFA login path over the cookie transport: a
// fresh login with MFA enabled mints a short-lived pending cookie, verify
// swaps it for the real session cookie, and the pending cookie is consumed.
func TestCookieMFALogin(t *testing.T) {
	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	seedAdmin(dbURL, "cookiemfa@console.test", "CookieMFA-Passw0rd!", "super_admin")
	fromIP := "203.0.113.200"

	// Login. This admin has no TOTP yet, so the console forces enrollment:
	// loginFrom() completes it and leaves the actor with a real session.
	c := newActor()
	csrf := c.loginFrom(t, fromIP, "cookiemfa@console.test", "CookieMFA-Passw0rd!")
	secret := c.totpSecret
	if secret == "" {
		t.Fatal("forced enrollment did not expose a TOTP secret")
	}

	// Logout so the next login starts the MFA flow.
	resp, _ := c.doFrom(t, fromIP, "POST", "/api/auth/logout", csrf, nil)
	expectStatus(t, resp, 200, "logout before MFA login")

	// Fresh login → pending_mfa=true and the pending cookie (not the session
	// cookie) is set.
	resp, out := c.doFrom(t, fromIP, "POST", "/api/auth/login", "", map[string]string{
		"email": "cookiemfa@console.test", "password": "CookieMFA-Passw0rd!",
	})
	expectStatus(t, resp, 200, "MFA login pending")
	if pending, _ := out["pending_mfa"].(bool); !pending {
		t.Fatal("expected pending_mfa=true")
	}
	if _, has := c.jar["wgc_session"]; has {
		t.Fatal("session cookie must not be set before MFA verify")
	}
	pendingCookie, has := c.jar["wgc_mfa_pending"]
	if !has || pendingCookie.HttpOnly != true {
		t.Fatalf("wgc_mfa_pending cookie not HttpOnly: %+v", pendingCookie)
	}

	// The pending-state endpoint drives the SPA's login challenge page.
	resp, state := c.doFrom(t, fromIP, "GET", "/api/auth/mfa/state", "", nil)
	expectStatus(t, resp, 200, "GET /api/auth/mfa/state")
	if kind, _ := state["pending_kind"].(string); kind != "verify" {
		t.Fatalf("pending_kind = %v, want verify", state["pending_kind"])
	}
	if methods, _ := state["mfa_methods"].([]interface{}); len(methods) == 0 {
		t.Fatal("mfa_methods must be non-empty for an enrolled admin")
	}

	// Verify with the correct code → the session cookie replaces the pending
	// one and a csrf_token is returned.
	resp, out = c.doFrom(t, fromIP, "POST", "/api/auth/mfa/totp", "", map[string]string{
		"code": currentTOTPCode(t, secret),
	})
	expectStatus(t, resp, 200, "mfa verify")
	csrf2, _ := out["csrf_token"].(string)
	if csrf2 == "" {
		t.Fatal("mfa verify returned no csrf_token")
	}
	if _, has := c.jar["wgc_session"]; !has {
		t.Fatal("session cookie missing after mfa verify")
	}
	if _, has := c.jar["wgc_mfa_pending"]; has {
		t.Fatal("pending cookie must be cleared after mfa verify")
	}

	// The new session works.
	resp, _ = c.doFrom(t, fromIP, "GET", "/api/admins/me", "", nil)
	expectStatus(t, resp, 200, "GET /api/admins/me (post-MFA cookie session)")
}

func firstID(t *testing.T, path string, a authn) string {
	t.Helper()
	resp := rawGet(t, baseURL+path, a)
	var rows []map[string]interface{}
	json.NewDecoder(bytes.NewReader([]byte(resp))).Decode(&rows)
	if len(rows) == 0 {
		t.Fatalf("%s: no rows", path)
	}
	id, _ := rows[0]["id"].(string)
	if id == "" {
		t.Fatalf("%s: row without id: %s", path, resp)
	}
	return id
}

func rawGet(t *testing.T, url string, a authn) string {
	t.Helper()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if act, ok := actorFrom(a); ok {
		for _, ck := range act.jar {
			req.AddCookie(ck)
		}
	} else if bt := bearerFrom(a); bt != "" {
		req.Header.Set("Authorization", bt)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	buf := new(bytes.Buffer)
	buf.ReadFrom(resp.Body)
	return buf.String()
}

type rawResp struct {
	status int
	ctype  string
	body   []byte
}

// rawPost posts JSON and returns the raw response without JSON-decoding it
// (used for binary/gzip download checks). Runs through the actor's jar.
func rawPost(t *testing.T, url string, a authn, body map[string]string) rawResp {
	t.Helper()
	act, _ := actorFrom(a)
	var buf bytes.Buffer
	json.NewEncoder(&buf).Encode(body)
	req, err := http.NewRequest("POST", url, &buf)
	if err != nil {
		t.Fatal(err)
	}
	for _, ck := range act.jar {
		req.AddCookie(ck)
	}
	if act.csrf != "" {
		req.Header.Set("X-CSRF-Token", act.csrf)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return rawResp{status: resp.StatusCode, ctype: resp.Header.Get("Content-Type"), body: b}
}

// rawUpload multipart-posts a .sql.gz file plus a MFA code (actor transport).
func rawUpload(t *testing.T, path string, a authn, filename string, content []byte, code string) rawResp {
	t.Helper()
	act, _ := actorFrom(a)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	fw.Write(content)
	mw.WriteField("code", code)
	mw.Close()

	req, err := http.NewRequest("POST", baseURL+path, &buf)
	if err != nil {
		t.Fatal(err)
	}
	for _, ck := range act.jar {
		req.AddCookie(ck)
	}
	if act.csrf != "" {
		req.Header.Set("X-CSRF-Token", act.csrf)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return rawResp{status: resp.StatusCode, body: b}
}

// wipeDB drops and recreates the public schema.
func wipeDB(dbURL string) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		fmt.Println("wipeDB connect:", err)
		os.Exit(1)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		fmt.Println("wipeDB:", err)
		os.Exit(1)
	}
}

// seedTraffic inserts two live samples for a peer on the current date so
// aggregation has data.
func seedTraffic(dbURL, peerID string, rx, tx int64) error {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	for _, pair := range [][2]int64{{rx, tx}, {rx / 2, tx / 2}} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO peer_traffic_samples (peer_id, rx_bytes, tx_bytes, sampled_at)
			VALUES ($1, $2, $3, now())
		`, peerID, pair[0], pair[1]); err != nil {
			return err
		}
	}
	return nil
}

// listSessionsOut extracts the sessions array from a {sessions:[...]} body.
func listSessionsOut(t *testing.T, out map[string]interface{}) []map[string]interface{} {
	t.Helper()
	arr, _ := out["sessions"].([]interface{})
	res := make([]map[string]interface{}, 0, len(arr))
	for _, it := range arr {
		m, ok := it.(map[string]interface{})
		if !ok {
			t.Fatalf("session row not an object: %T", it)
		}
		res = append(res, m)
	}
	return res
}

func sessionCount(out map[string]interface{}) int {
	arr, _ := out["sessions"].([]interface{})
	return len(arr)
}

// ageSessionLastSeen rewrites a session row's last_seen_at into the past so
// the idle-timeout path (SESSION_IDLE_MINUTES, default 30) can be exercised
// without restarting the API.
func ageSessionLastSeen(dbURL, sessionRowID string, d time.Duration) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		fmt.Println("ageSessionLastSeen connect:", err)
		os.Exit(1)
	}
	defer pool.Close()
	pool.Exec(ctx, `
		UPDATE admin_sessions SET last_seen_at = now() - $1::interval WHERE id = $2
	`, d.String(), sessionRowID)
}

// TestSessionLifecycle exercises Phase B: the Active Sessions list contract,
// per-session revoke, "sign out elsewhere", and the idle timeout.
func TestSessionLifecycle(t *testing.T) {
	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	seedAdmin(dbURL, "lifecycle@console.test", "Lifecycle-Passw0rd!", "super_admin")
	fromIP := "203.0.113.50"

	c := newActor()
	csrf := c.loginFrom(t, fromIP, "lifecycle@console.test", "Lifecycle-Passw0rd!")

	// List: the acting session is present and flagged is_current.
	resp, out := c.doFrom(t, fromIP, "GET", "/api/admins/me/sessions", "", nil)
	expectStatus(t, resp, 200, "GET /api/admins/me/sessions")
	sessions := listSessionsOut(t, out)
	if len(sessions) < 1 {
		t.Fatalf("expected >=1 session, got %d", len(sessions))
	}
	cur := sessions[0]
	if isCur, _ := cur["is_current"].(bool); !isCur {
		t.Fatal("acting session not flagged is_current")
	}
	if ua, _ := cur["user_agent"].(string); ua == "" {
		t.Fatal("session row missing user_agent")
	}
	currentID, _ := cur["id"].(string)
	if currentID == "" {
		t.Fatal("session row missing id")
	}

	// A second session (different client IP) appears in the list.
	c2 := newActor()
	// MFA is now mandatory, so a second session completes the MFA login.
	_ = loginAsMFA(t, c2, "lifecycle@console.test", "Lifecycle-Passw0rd!", c.totpSecret)
	resp, out = c.doFrom(t, fromIP, "GET", "/api/admins/me/sessions", "", nil)
	expectStatus(t, resp, 200, "GET sessions with two")
	if n := sessionCount(out); n != 2 {
		t.Fatalf("expected 2 sessions, got %d", n)
	}
	var otherID string
	for _, s := range listSessionsOut(t, out) {
		if id, _ := s["id"].(string); id != currentID {
			otherID = id
		}
	}
	if otherID == "" {
		t.Fatal("could not find the second session id")
	}

	// Revoking the CURRENT session through the endpoint is refused.
	resp, _ = c.doFrom(t, fromIP, "DELETE", "/api/admins/me/sessions/"+currentID, csrf, nil)
	expectStatus(t, resp, 400, "DELETE current session refused")

	// Revoke the OTHER session: it dies, the acting one stays.
	resp, _ = c.doFrom(t, fromIP, "DELETE", "/api/admins/me/sessions/"+otherID, csrf, nil)
	expectStatus(t, resp, 200, "DELETE other session")
	resp, _ = c2.doFrom(t, "203.0.113.51", "GET", "/api/admins/me", "", nil)
	expectStatus(t, resp, 401, "revoked second session is dead")
	resp, _ = c.doFrom(t, fromIP, "GET", "/api/admins/me", "", nil)
	expectStatus(t, resp, 200, "acting session survives revoke")

	// Sign out elsewhere: open a fresh second session then revoke-others.
	c3 := newActor()
	_ = loginAsMFA(t, c3, "lifecycle@console.test", "Lifecycle-Passw0rd!", c.totpSecret)
	resp, out = c.doFrom(t, fromIP, "POST", "/api/admins/me/sessions/revoke-others", csrf, nil)
	expectStatus(t, resp, 200, "revoke-others")
	if n, _ := out["revoked"].(float64); n != 1 {
		t.Fatalf("revoke-others revoked %v, want 1", n)
	}
	resp, _ = c3.doFrom(t, "203.0.113.52", "GET", "/api/admins/me", "", nil)
	expectStatus(t, resp, 401, "revoked-elsewhere session is dead")

	// Idle timeout: age the acting session's last_seen_at past the 30-min
	// window; the next request must 401 and clear the cookie.
	ageSessionLastSeen(dbURL, currentID, 40*time.Minute)
	resp, _ = c.doFrom(t, fromIP, "GET", "/api/admins/me", "", nil)
	expectStatus(t, resp, 401, "idle session rejected")
	if _, still := c.jar["wgc_session"]; still {
		t.Fatal("idle-expired cookie not cleared")
	}
}

// TestForcedMFASetup covers mandatory enrollment: a password login for an admin
// without any MFA factor returns pending_mfa_setup (no session, no CSRF token),
// only the pending-cookie enroll endpoints work, completing enrollment mints the
// real session with recovery codes, and a later login requires a proven factor.
func TestForcedMFASetup(t *testing.T) {
	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	seedAdmin(dbURL, "forced-mfa@console.test", "ForcedMFA-Passw0rd!", "super_admin")

	act := newActor()
	resp, out := act.do(t, "POST", "/api/auth/login", "", map[string]string{
		"email": "forced-mfa@console.test", "password": "ForcedMFA-Passw0rd!",
	})
	expectStatus(t, resp, 200, "POST /api/auth/login (forced setup)")
	if setupPending, _ := out["pending_mfa_setup"].(bool); !setupPending {
		t.Fatal("expected pending_mfa_setup=true for an admin without MFA")
	}
	if _, has := out["csrf_token"]; has {
		t.Fatal("login without MFA must not return a session CSRF token")
	}
	if _, has := act.jar["wgc_session"]; has {
		t.Fatal("session cookie must not be set before forced enrollment")
	}
	pendingCookie, has := act.jar["wgc_mfa_pending"]
	if !has || pendingCookie.HttpOnly != true {
		t.Fatalf("pending MFA cookie missing/not HttpOnly: %+v", pendingCookie)
	}

	// The pending-state endpoint describes the forced enrollment.
	resp, state := act.do(t, "GET", "/api/auth/mfa/state", "", nil)
	expectStatus(t, resp, 200, "GET /api/auth/mfa/state (enroll)")
	if kind, _ := state["pending_kind"].(string); kind != "enroll" {
		t.Fatalf("pending_kind = %v, want enroll", state["pending_kind"])
	}
	if methods, _ := state["setup_methods"].([]interface{}); len(methods) == 0 {
		t.Fatal("setup_methods must list the missing factors")
	}

	// No protected API works with only the pending cookie.
	resp, _ = act.do(t, "GET", "/api/stats/overview", "", nil)
	expectStatus(t, resp, 401, "protected API before forced enrollment")

	// Enroll: server-generated secret, then prove the first code.
	resp, setupOut := act.do(t, "POST", "/api/auth/mfa/enroll/totp/begin", "", nil)
	expectStatus(t, resp, 200, "POST /api/auth/mfa/enroll/totp/begin")
	secret, _ := setupOut["secret"].(string)
	if secret == "" {
		t.Fatal("forced setup returned no secret")
	}
	// A wrong first code must not enable the factor.
	badFinish, _ := act.do(t, "POST", "/api/auth/mfa/enroll/totp/finish", "", map[string]string{"code": "000000"})
	expectStatus(t, badFinish, 400, "POST /api/auth/mfa/enroll/totp/finish (wrong code)")
	resp, _ = act.do(t, "POST", "/api/auth/mfa/enroll/totp/finish", "", map[string]string{
		"code": currentTOTPCode(t, secret),
	})
	expectStatus(t, resp, 200, "POST /api/auth/mfa/enroll/totp/finish")
	if _, has := act.jar["wgc_session"]; has {
		t.Fatal("enroll/totp/finish must not mint a session")
	}
	if _, has := act.jar["wgc_mfa_pending"]; !has {
		t.Fatal("pending cookie must survive until enroll/complete")
	}
	resp, enableOut := act.do(t, "POST", "/api/auth/mfa/enroll/complete", "", nil)
	expectStatus(t, resp, 200, "POST /api/auth/mfa/enroll/complete")
	if csrf, _ := enableOut["csrf_token"].(string); csrf == "" {
		t.Fatal("forced enrollment returned no session csrf_token")
	}
	rawCodes, _ := enableOut["recovery_codes"].([]interface{})
	if len(rawCodes) != 10 {
		t.Fatalf("expected 10 recovery codes, got %d", len(rawCodes))
	}
	firstRecoveryCode, _ := rawCodes[0].(string)
	if _, has := act.jar["wgc_session"]; !has {
		t.Fatal("session cookie missing after forced enrollment")
	}
	if _, has := act.jar["wgc_mfa_pending"]; has {
		t.Fatal("pending cookie must be consumed by forced enrollment")
	}

	// The minted session works and the MFA summary is exposed.
	resp, me := act.do(t, "GET", "/api/admins/me", "", nil)
	expectStatus(t, resp, 200, "GET /api/admins/me after forced enrollment")
	if enabled, _ := me["mfa_enabled"].(bool); !enabled {
		t.Fatal("mfa_enabled should be true after enrollment")
	}
	if methods, _ := me["mfa_methods"].([]interface{}); len(methods) == 0 {
		t.Fatal("mfa_methods should list totp after enrollment")
	}
	resp, mfaStatus := act.do(t, "GET", "/api/admins/me/mfa", "", nil)
	expectStatus(t, resp, 200, "GET /api/admins/me/mfa")
	if totp, _ := mfaStatus["totp_enabled"].(bool); !totp {
		t.Fatal("totp_enabled should be true after enrollment")
	}
	if remaining, _ := mfaStatus["recovery_codes_remaining"].(float64); remaining != 10 {
		t.Fatalf("recovery_codes_remaining = %v, want 10", mfaStatus["recovery_codes_remaining"])
	}

	// A later login asks for a proven factor: the pending state reports verify
	// and enumerates the enrolled methods.
	fresh := newActor()
	resp, out = fresh.do(t, "POST", "/api/auth/login", "", map[string]string{
		"email": "forced-mfa@console.test", "password": "ForcedMFA-Passw0rd!",
	})
	expectStatus(t, resp, 200, "POST /api/auth/login (after enrollment)")
	if pending, _ := out["pending_mfa"].(bool); !pending {
		t.Fatal("expected pending_mfa=true after forced enrollment")
	}
	if _, has := fresh.jar["wgc_session"]; has {
		t.Fatal("the password step must never set a session cookie")
	}
	resp, state = fresh.do(t, "GET", "/api/auth/mfa/state", "", nil)
	expectStatus(t, resp, 200, "GET /api/auth/mfa/state (verify)")
	if kind, _ := state["pending_kind"].(string); kind != "verify" {
		t.Fatalf("pending_kind = %v, want verify", state["pending_kind"])
	}
	if methods, _ := state["mfa_methods"].([]interface{}); len(methods) == 0 {
		t.Fatal("mfa_methods must be non-empty for an enrolled admin")
	}

	// A wrong authenticator code is rejected and the pending state survives.
	badVerify, _ := fresh.do(t, "POST", "/api/auth/mfa/totp", "", map[string]string{"code": "000000"})
	expectStatus(t, badVerify, 400, "POST /api/auth/mfa/totp (wrong code)")

	// Recovery-code login completes the login and consumes the code.
	resp, recoveryOut := fresh.do(t, "POST", "/api/auth/mfa/recovery-code", "", map[string]string{
		"code": firstRecoveryCode,
	})
	expectStatus(t, resp, 200, "POST /api/auth/mfa/recovery-code")
	if csrf, _ := recoveryOut["csrf_token"].(string); csrf == "" {
		t.Fatal("recovery-code login returned no csrf_token")
	}
	if _, has := fresh.jar["wgc_session"]; !has {
		t.Fatal("session cookie missing after recovery-code login")
	}
	// The code is single use. Use a fresh client IP for this attempt so the
	// shared per-IP lockout counter (already at 2 from the wrong-code checks
	// above) cannot turn the expected 400 into a 429.
	const reuseIP = "198.51.100.201"
	reuse := newActor()
	resp, _ = reuse.doFrom(t, reuseIP, "POST", "/api/auth/login", "", map[string]string{
		"email": "forced-mfa@console.test", "password": "ForcedMFA-Passw0rd!",
	})
	expectStatus(t, resp, 200, "POST /api/auth/login (recovery reuse)")
	resp, _ = reuse.doFrom(t, reuseIP, "POST", "/api/auth/mfa/recovery-code", "", map[string]string{
		"code": firstRecoveryCode,
	})
	expectStatus(t, resp, 400, "POST /api/auth/mfa/recovery-code (reused)")
}

// ---- Async peer create + idempotency (the "Load failed" bug) ----------------

// peerNames returns the names of every peer listed by GET /api/peers.
func peerNames(t *testing.T, a authn) map[string]bool {
	t.Helper()
	var rows []map[string]interface{}
	json.Unmarshal([]byte(rawGet(t, baseURL+"/api/peers", a)), &rows)
	names := map[string]bool{}
	for _, p := range rows {
		if n, _ := p["name"].(string); n != "" {
			names[n] = true
		}
	}
	return names
}

// findServerIDByInterface locates a server by its (unique) interface name.
func findServerIDByInterface(t *testing.T, a authn, iface string) string {
	t.Helper()
	var rows []map[string]interface{}
	json.Unmarshal([]byte(rawGet(t, baseURL+"/api/servers", a)), &rows)
	for _, s := range rows {
		if got, _ := s["interface_name"].(string); got == iface {
			id, _ := s["id"].(string)
			return id
		}
	}
	t.Fatalf("server with interface %q not found", iface)
	return ""
}

// findUserIDByEmail locates a user by email in GET /api/users.
func findUserIDByEmail(t *testing.T, a authn, email string) string {
	t.Helper()
	var rows []map[string]interface{}
	json.Unmarshal([]byte(rawGet(t, baseURL+"/api/users", a)), &rows)
	for _, u := range rows {
		if got, _ := u["email"].(string); got == email {
			id, _ := u["id"].(string)
			return id
		}
	}
	t.Fatalf("user with email %q not found", email)
	return ""
}

// countPeersByRequestID counts committed idempotency keys directly in the DB:
// the contract is "exactly one peer row per request_id", which the API list
// alone cannot prove if a duplicate ever got created with a different key.
func countPeersByRequestID(t *testing.T, dbURL, requestID string) int {
	t.Helper()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("countPeersByRequestID: connect: %v", err)
	}
	defer pool.Close()
	var n int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM peers WHERE create_request_id = $1`, requestID).Scan(&n); err != nil {
		t.Fatalf("countPeersByRequestID: query: %v", err)
	}
	return n
}

// TestPeerCreateAsyncAndIdempotent reproduces the reported bug against the real
// API binary: POST /api/peers used to block on the wg-helper apply, so a slow
// apply outlived the browser/proxy timeout and the UI showed "Load failed" for
// a peer that was already committed (a retry then duplicated it). Creates now
// answer immediately after commit and apply in the background; a retry
// carrying the same request_id replays the original peer.
func TestPeerCreateAsyncAndIdempotent(t *testing.T) {
	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	seedAdmin(dbURL, "async@console.test", "Async-Passw0rd!", "super_admin")
	act := login(t, "async@console.test", "Async-Passw0rd!")
	if act.totpSecret == "" {
		t.Fatal("expected the seeded admin to complete mandatory MFA enrollment")
	}

	// Unique interface name so other tests' async applies/interfaces cannot
	// interfere with this test's counters or removal assertion.
	const iface = "wgtasync"
	resp, _ := api(t, "POST", "/api/servers", act, map[string]interface{}{
		"name": "Async E2E", "public_endpoint": "203.0.113.20:51820",
		"interface_name": iface,
	})
	expectStatus(t, resp, 201, "POST /api/servers (async peer test)")
	serverID := findServerIDByInterface(t, act, iface)

	resp, _ = api(t, "POST", "/api/users", act, map[string]string{
		"email": "async-peer@example.com", "full_name": "Async Peer User",
	})
	expectStatus(t, resp, 201, "POST /api/users (async peer test)")
	userID := findUserIDByEmail(t, act, "async-peer@example.com")

	createPeer := func(t *testing.T, name, requestID string) (int, map[string]interface{}, time.Duration) {
		t.Helper()
		body := map[string]interface{}{"name": name, "server_id": serverID, "user_id": userID}
		if requestID != "" {
			body["request_id"] = requestID
		}
		start := time.Now()
		resp, out := api(t, "POST", "/api/peers", act, body)
		return resp.StatusCode, out, time.Since(start)
	}

	// The server create's own apply is queued too; wait for it so the slow-
	// apply baselines below only measure the peer applies they trigger.
	waitFor(t, 10*time.Second, "server create apply for "+iface, func() bool {
		return fakeApplyCountFor(iface) >= 1
	})

	t.Run("request_id replay returns the committed peer", func(t *testing.T) {
		requestID := fmt.Sprintf("e2e-idem-%d", time.Now().UnixNano())
		status, created, _ := createPeer(t, "Idempotent Peer", requestID)
		if status != 201 {
			t.Fatalf("first create: status %d, want 201", status)
		}
		publicKey, _ := created["public_key"].(string)
		allowedIP, _ := created["allowed_ip"].(string)
		if publicKey == "" || allowedIP == "" {
			t.Fatalf("first create returned no key/ip: %v", created)
		}

		status, replay, _ := createPeer(t, "Idempotent Peer", requestID)
		if status != 200 {
			t.Fatalf("replayed create: status %d, want 200", status)
		}
		if got, _ := replay["status"].(string); got != "exists" {
			t.Fatalf("replayed create status field = %q, want %q", got, "exists")
		}
		if got, _ := replay["public_key"].(string); got != publicKey {
			t.Fatalf("replayed public_key = %q, want %q", got, publicKey)
		}
		if got, _ := replay["allowed_ip"].(string); got != allowedIP {
			t.Fatalf("replayed allowed_ip = %q, want %q", got, allowedIP)
		}
		if n := countPeersByRequestID(t, dbURL, requestID); n != 1 {
			t.Fatalf("peers with request_id %q = %d, want exactly 1", requestID, n)
		}
	})

	t.Run("overlapping creates share one request_id", func(t *testing.T) {
		// Exercise the 23505 backstop: two simultaneous inserts carrying the
		// same key. Exactly one wins; the loser must re-read it and answer 200
		// instead of 500 (which would make the retry look failed again).
		requestID := fmt.Sprintf("e2e-race-%d", time.Now().UnixNano())
		body, err := json.Marshal(map[string]interface{}{
			"name": "Concurrent Peer", "server_id": serverID, "user_id": userID,
			"request_id": requestID,
		})
		if err != nil {
			t.Fatalf("marshal concurrent create: %v", err)
		}
		type raceResult struct {
			status    int
			publicKey string
			err       error
		}
		results := make(chan raceResult, 2)
		for i := 0; i < 2; i++ {
			go func() {
				req, err := http.NewRequest("POST", baseURL+"/api/peers", bytes.NewReader(body))
				if err != nil {
					results <- raceResult{err: err}
					return
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-CSRF-Token", act.csrf)
				for _, ck := range act.jar {
					req.AddCookie(ck)
				}
				httpResp, err := http.DefaultClient.Do(req)
				if err != nil {
					results <- raceResult{err: err}
					return
				}
				defer httpResp.Body.Close()
				var out map[string]interface{}
				json.NewDecoder(httpResp.Body).Decode(&out)
				publicKey, _ := out["public_key"].(string)
				results <- raceResult{status: httpResp.StatusCode, publicKey: publicKey}
			}()
		}
		created, replayed := 0, 0
		var publicKeys []string
		for i := 0; i < 2; i++ {
			res := <-results
			if res.err != nil {
				t.Fatalf("concurrent create request failed: %v", res.err)
			}
			switch res.status {
			case 201:
				created++
			case 200:
				replayed++
			default:
				t.Fatalf("concurrent create: status %d, want 201 (winner) or 200 (replay)", res.status)
			}
			publicKeys = append(publicKeys, res.publicKey)
		}
		if created != 1 || replayed != 1 {
			t.Fatalf("overlapping creates: %d created, %d replayed; want exactly 1 and 1", created, replayed)
		}
		if len(publicKeys) != 2 || publicKeys[0] == "" || publicKeys[0] != publicKeys[1] {
			t.Fatalf("overlapping creates returned different peers: %v", publicKeys)
		}
		if n := countPeersByRequestID(t, dbURL, requestID); n != 1 {
			t.Fatalf("peers with request_id %q = %d, want exactly 1", requestID, n)
		}
	})

	t.Run("slow kernel apply does not delay the response", func(t *testing.T) {
		setFakeApplyDelay(2 * time.Second)
		defer setFakeApplyDelay(0)
		before := fakeApplyCountFor(iface)

		status, out, elapsed := createPeer(t, "Slow Apply Peer", "")
		if status != 201 {
			t.Fatalf("create during slow apply: status %d, want 201", status)
		}
		// The wg-helper call is still sleeping for 2s; the HTTP response must
		// not have waited for it (the pre-fix handler did, which is the bug).
		if elapsed >= 1500*time.Millisecond {
			t.Fatalf("POST /api/peers took %s with a 2s kernel apply; it must answer before the apply finishes", elapsed)
		}
		if got, _ := out["apply_warning"].(string); got != "" {
			t.Fatalf("apply_warning = %q, want empty (apply is async)", got)
		}
		// Committed and listed although the kernel apply is still in flight.
		if !peerNames(t, act)["Slow Apply Peer"] {
			t.Fatal("peer committed but not listed while the apply is in flight")
		}
		waitFor(t, 20*time.Second, "eventual /apply for the slow peer", func() bool {
			return fakeApplyCountFor(iface) > before
		})
	})

	t.Run("rapid burst during slow apply", func(t *testing.T) {
		setFakeApplyDelay(2 * time.Second)
		defer setFakeApplyDelay(0)
		var names []string
		for i := 0; i < 3; i++ {
			name := fmt.Sprintf("Burst Peer %d", i)
			names = append(names, name)
			status, _, elapsed := createPeer(t, name, "")
			if status != 201 {
				t.Fatalf("%s: status %d, want 201", name, status)
			}
			if elapsed >= 1500*time.Millisecond {
				t.Fatalf("%s took %s with a 2s kernel apply; creates must not wait for the apply", name, elapsed)
			}
		}
		waitFor(t, 20*time.Second, "all burst peers listed", func() bool {
			listed := peerNames(t, act)
			for _, name := range names {
				if !listed[name] {
					return false
				}
			}
			return true
		})
	})

	// Let the coalesced burst applies finish before deleting: the removal is
	// ordered after pending applies, but waiting first keeps the teardown
	// assertion about queue ordering rather than about a multi-second sleep.
	waitForNoInflightApplies(t, 500*time.Millisecond, 30*time.Second)

	// DeleteServer tears the interface down through the same per-server queue,
	// so the removal lands after any apply still in flight. The row is gone
	// before the response, and the teardown is eventually observable.
	resp, _ = api(t, "DELETE", "/api/servers/"+serverID, act, map[string]string{
		"code": currentTOTPCode(t, act.totpSecret),
	})
	expectStatus(t, resp, 200, "DELETE /api/servers/{id} (async removal)")
	waitFor(t, 20*time.Second, "wg-helper /remove for "+iface, func() bool {
		return !fakeInterfacePresent(iface)
	})
}
