package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/wireguard-console/backend/internal/auth"
	"github.com/wireguard-console/backend/internal/db"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

func ClaimUser(store *Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Token     string `json:"token"`
			FullName  string `json:"full_name"`
			PublicKey string `json:"public_key"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request body")
			return
		}

		ctx := context.Background()

		// Key material is generated before the transaction so the row locks
		// below are held only for the database work.
		peerKey, err := wgtypes.GenerateKey()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to generate key")
			return
		}
		// Keep the generated private key (encrypted) so the console can
		// re-download this peer's config later.
		encSvc, err := auth.NewEncryptionService()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Encryption is not configured")
			return
		}
		privEnc, err := encSvc.Encrypt(peerKey.String())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to encrypt peer key")
			return
		}

		// Consuming the invite, activating the user and creating the peer is
		// one transaction: either all of it happens or none of it does, and
		// the row locks serialise concurrent claims of the same token.
		tx, err := store.pool.Begin(ctx)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to begin transaction")
			return
		}
		defer tx.Rollback(ctx)

		// Only a user still awaiting activation may claim. A suspended or
		// removed user's leftover invite must not undo the admin's action.
		var inviteID, userID uuid.UUID
		err = tx.QueryRow(ctx, `
			SELECT i.id, i.user_id
			FROM invites i
			JOIN users u ON u.id = i.user_id
			WHERE i.token_hash = $1 AND i.accepted_at IS NULL AND i.expires_at > now()
			  AND u.status = 'invited'
			FOR UPDATE OF i, u
		`, hashToken(req.Token)).Scan(&inviteID, &userID)
		if err != nil {
			writeError(w, http.StatusNotFound, "Invalid or expired invite")
			return
		}

		tag, err := tx.Exec(ctx, `
			UPDATE invites SET accepted_at = now() WHERE id = $1 AND accepted_at IS NULL
		`, inviteID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to update invite")
			return
		}
		if tag.RowsAffected() != 1 {
			writeError(w, http.StatusNotFound, "Invalid or expired invite")
			return
		}

		tag, err = tx.Exec(ctx, `
			UPDATE users
			SET status = 'active', activated_at = now(), updated_at = now()
			WHERE id = $1 AND status = 'invited'
		`, userID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to activate user")
			return
		}
		if tag.RowsAffected() != 1 {
			writeError(w, http.StatusNotFound, "Invalid or expired invite")
			return
		}

		// Get server and calculate allowed IP
		var server struct {
			ID                  uuid.UUID
			ListenPort          int
			NetworkCIDR         string
			DNSServers          []string
			DefaultAllowedIPs   string
			PublicKey           string
			Endpoint            string
			MTU                 int
			PersistentKeepalive int
		}
		err = tx.QueryRow(ctx, `
			SELECT id, listen_port, network_cidr::text, dns_servers, default_allowed_ips,
			       server_public_key, public_endpoint, mtu, persistent_keepalive
			FROM servers
			WHERE status = 'active'
			LIMIT 1
		`).Scan(&server.ID, &server.ListenPort, &server.NetworkCIDR, &server.DNSServers,
			&server.DefaultAllowedIPs, &server.PublicKey, &server.Endpoint, &server.MTU, &server.PersistentKeepalive)

		if err != nil {
			writeError(w, http.StatusInternalServerError, "No active server found")
			return
		}

		// Allocate the next free IP in the server's network.
		allowedIP, err := nextAvailableIP(ctx, tx, server.ID.String())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "No free addresses on the server: "+err.Error())
			return
		}

		// Create peer
		peerID := uuid.New()
		_, err = tx.Exec(ctx, `
			INSERT INTO peers (id, user_id, server_id, name, public_key, allowed_ip, preshared_key_encrypted, private_key_encrypted, status)
			VALUES ($1, $2, $3, $4, $5, $6, '', $7, 'active')
		`, peerID, userID, server.ID, req.FullName+"'s Device", peerKey.PublicKey().String(), allowedIP, privEnc)

		if err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to create peer")
			return
		}

		if err := tx.Commit(ctx); err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to complete claim")
			return
		}

		// Queue the kernel apply instead of waiting on wg-helper: the invite is
		// already consumed and the peer committed, so the user must get the
		// client config even when the apply is slow.
		requestServerSync(store.pool, server.ID)

		// Real client config (private key included for immediate import).
		peer := &db.Peer{Name: req.FullName + "'s Device", PublicKey: peerKey.PublicKey().String(), AllowedIP: allowedIP}
		srv := &db.Server{
			PublicEndpoint: server.Endpoint, ListenPort: server.ListenPort,
			ServerPublicKey: server.PublicKey, DNSServers: server.DNSServers,
			DefaultAllowedIPs: server.DefaultAllowedIPs, MTU: server.MTU,
			PersistentKeepalive: server.PersistentKeepalive,
		}
		config := generateWireGuardConfig(peer, srv, peerKey.String())

		writeJSON(w, http.StatusOK, map[string]interface{}{
			"peer_id": peerID.String(),
			"config":  config,
		})
	}
}

// GetClaimLinkStatus lets the public claim page check an invite before showing
// the form, so an expired / already-used / unknown link can render a persistent
// full-screen error instead of a form that cannot succeed. Always 200 so the
// UI can distinguish the reasons without treating them as transport errors.
func GetClaimLinkStatus(store *Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := r.PathValue("token")
		if token == "" {
			writeJSON(w, http.StatusOK, map[string]interface{}{"valid": false, "reason": "invalid"})
			return
		}

		ctx := context.Background()
		var acceptedAt *time.Time
		var expiresAt time.Time
		var userStatus string
		err := store.pool.QueryRow(ctx, `
			SELECT i.accepted_at, i.expires_at, u.status
			FROM invites i JOIN users u ON u.id = i.user_id
			WHERE i.token_hash = $1
		`, hashToken(token)).Scan(&acceptedAt, &expiresAt, &userStatus)
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]interface{}{"valid": false, "reason": "invalid"})
			return
		}
		if acceptedAt != nil {
			writeJSON(w, http.StatusOK, map[string]interface{}{"valid": false, "reason": "used"})
			return
		}
		if !time.Now().Before(expiresAt) {
			writeJSON(w, http.StatusOK, map[string]interface{}{"valid": false, "reason": "expired"})
			return
		}
		// Mirrors ClaimUser: a suspended/removed user's invite cannot be used.
		if userStatus != "invited" {
			writeJSON(w, http.StatusOK, map[string]interface{}{"valid": false, "reason": "revoked"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"valid": true, "reason": "ok"})
	}
}
