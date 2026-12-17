package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	stdpath "path"
	"strings"
	"time"

	"vigil/internal/addons"
	"vigil/internal/audit"
	"vigil/internal/auth"
	"vigil/internal/db"
	"vigil/internal/validate"
)

// TelemetryBroker is set from main.go during startup.
var TelemetryBroker *addons.TelemetryBroker

// WebSocketHub is set from main.go during startup.
var WebSocketHub *addons.WebSocketHub

// addonClient is a shared HTTP client for outbound requests to add-ons.
// Long timeout because some add-on actions (ZFS `zpool create`, `zpool scrub`,
// long running SMART long-selftests, etc.) legitimately take minutes — a short
// timeout would cancel the context mid-operation and SIGKILL the agent's child
// process. The per-request context still cuts off if the client disconnects.
var addonClient = &http.Client{Timeout: 5 * time.Minute}

// registryClient is a shared HTTP client for container registry lookups.
var registryClient = &http.Client{Timeout: 10 * time.Second}

// ─── Add-on CRUD ─────────────────────────────────────────────────────────

// RegisterAddon validates the manifest and stores the add-on.
// POST /api/addons
func RegisterAddon(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ManifestJSON json.RawMessage `json:"manifest"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		JSONError(w, "Invalid JSON", http.StatusBadRequest)
		return
	}
	if len(req.ManifestJSON) == 0 {
		JSONError(w, "manifest is required", http.StatusBadRequest)
		return
	}

	manifest, err := addons.ValidateManifest(req.ManifestJSON)
	if err != nil {
		JSONError(w, fmt.Sprintf("Invalid manifest: %v", err), http.StatusBadRequest)
		return
	}

	id, err := addons.Register(db.DB, manifest.Name, manifest.Version,
		manifest.Description, string(req.ManifestJSON))
	if err != nil {
		log.Printf("❌ Register addon: %v", err)
		JSONError(w, "Failed to register add-on", http.StatusInternalServerError)
		return
	}

	addon, _ := addons.Get(db.DB, id)
	log.Printf("📦 Add-on registered: %s v%s (id=%d)", manifest.Name, manifest.Version, id)
	w.WriteHeader(http.StatusCreated)
	JSONResponse(w, addon)
}

// ListAddons returns all registered add-ons.
// GET /api/addons
func ListAddons(w http.ResponseWriter, r *http.Request) {
	list, err := addons.List(db.DB)
	if err != nil {
		log.Printf("❌ List addons: %v", err)
		JSONError(w, "Failed to list add-ons", http.StatusInternalServerError)
		return
	}
	if list == nil {
		list = []addons.Addon{}
	}
	JSONResponse(w, list)
}

// GetAddon returns a single add-on with its full manifest.
// GET /api/addons/{id}
func GetAddon(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		JSONError(w, "Invalid add-on ID", http.StatusBadRequest)
		return
	}

	addon, err := addons.Get(db.DB, id)
	if err != nil {
		log.Printf("❌ Get addon: %v", err)
		JSONError(w, "Failed to get add-on", http.StatusInternalServerError)
		return
	}
	if addon == nil {
		JSONError(w, "Add-on not found", http.StatusNotFound)
		return
	}

	// Return the addon with its parsed manifest
	var manifest json.RawMessage
	if err := json.Unmarshal([]byte(addon.ManifestJSON), &manifest); err != nil {
		manifest = json.RawMessage(addon.ManifestJSON)
	}

	JSONResponse(w, map[string]interface{}{
		"addon":    addon,
		"manifest": manifest,
	})
}

// DeregisterAddon removes an add-on.
// Requires the user's password for confirmation.
// DELETE /api/addons/{id}
func DeregisterAddon(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		JSONError(w, "Invalid add-on ID", http.StatusBadRequest)
		return
	}

	var req struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		JSONError(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	// Verify the user's password
	session := auth.GetSessionFromContext(r)
	if session == nil {
		JSONError(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	var storedHash string
	if err := db.DB.QueryRow("SELECT password_hash FROM users WHERE id = ?", session.UserID).Scan(&storedHash); err != nil {
		JSONError(w, "Failed to verify password", http.StatusInternalServerError)
		return
	}
	if !auth.CheckPassword(storedHash, req.Password) {
		JSONError(w, "Incorrect password", http.StatusUnauthorized)
		return
	}

	addon, _ := addons.Get(db.DB, id)
	if addon == nil {
		JSONError(w, "Add-on not found", http.StatusNotFound)
		return
	}

	if err := addons.Deregister(db.DB, id); err != nil {
		log.Printf("❌ Deregister addon: %v", err)
		JSONError(w, "Failed to deregister add-on", http.StatusInternalServerError)
		return
	}

	log.Printf("📦 Add-on deregistered: %s (id=%d, by=%s)", addon.Name, id, session.Username)
	JSONResponse(w, map[string]string{"status": "deregistered"})
}

// SetAddonEnabled enables or disables an add-on.
// Requires the user's password for confirmation.
// PUT /api/addons/{id}/enabled
func SetAddonEnabled(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		JSONError(w, "Invalid add-on ID", http.StatusBadRequest)
		return
	}

	var req struct {
		Enabled  bool   `json:"enabled"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		JSONError(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	// Verify the user's password
	session := auth.GetSessionFromContext(r)
	if session == nil {
		JSONError(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	var storedHash string
	if err := db.DB.QueryRow("SELECT password_hash FROM users WHERE id = ?", session.UserID).Scan(&storedHash); err != nil {
		JSONError(w, "Failed to verify password", http.StatusInternalServerError)
		return
	}
	if !auth.CheckPassword(storedHash, req.Password) {
		JSONError(w, "Incorrect password", http.StatusUnauthorized)
		return
	}

	if err := addons.SetEnabled(db.DB, id, req.Enabled); err != nil {
		log.Printf("❌ Set addon enabled: %v", err)
		JSONError(w, "Failed to update add-on", http.StatusInternalServerError)
		return
	}

	action := "enabled"
	if !req.Enabled {
		action = "disabled"
	}
	addon, _ := addons.Get(db.DB, id)
	if addon != nil {
		log.Printf("📦 Add-on %s: %s (id=%d, by=%s)", action, addon.Name, id, session.Username)
	}

	audit.LogEvent(db.DB, r, session.UserID, session.Username, "addon_toggle", "addon", fmt.Sprintf("%d", id), action, "success")
	JSONResponse(w, map[string]interface{}{
		"status":  "updated",
		"enabled": req.Enabled,
	})
}

// ─── Admin Add-on Registration (UI Flow) ─────────────────────────────────

// CreateAddonFromUI creates a new add-on record with name + URL and binds
// the pre-generated registration token to it.
// POST /api/addons/register
func CreateAddonFromUI(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name  string `json:"name"`
		URL   string `json:"url"`
		Token string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		JSONError(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	// ── Validate inputs ──────────────────────────────────────────────
	if req.Name == "" {
		JSONError(w, "name is required", http.StatusBadRequest)
		return
	}
	if len(req.Name) > 128 {
		JSONError(w, "name must be 128 characters or fewer", http.StatusBadRequest)
		return
	}
	if req.Token == "" {
		JSONError(w, "token is required", http.StatusBadRequest)
		return
	}
	if len(req.URL) > 512 {
		JSONError(w, "URL must be 512 characters or fewer", http.StatusBadRequest)
		return
	}

	// ── Validate the pre-generated token ─────────────────────────────
	tok, err := addons.GetRegistrationToken(db.DB, req.Token)
	if err != nil {
		log.Printf("❌ Register addon — token lookup: %v", err)
		JSONError(w, "Failed to validate token", http.StatusInternalServerError)
		return
	}
	if tok == nil {
		JSONError(w, "Invalid or expired token", http.StatusUnauthorized)
		return
	}
	if tok.UsedAt != nil {
		JSONError(w, "Token has already been used", http.StatusConflict)
		return
	}

	// ── Create the add-on ────────────────────────────────────────────
	addonID, err := addons.RegisterWithURL(db.DB, req.Name, req.URL)
	if err != nil {
		log.Printf("❌ Register addon from UI: %v", err)
		JSONError(w, "Failed to register add-on", http.StatusInternalServerError)
		return
	}

	// Consume the pre-generated token — bind it to this addon
	if err := addons.ConsumeRegistrationToken(db.DB, req.Token, addonID); err != nil {
		log.Printf("⚠️  Could not bind token to addon: %v", err)
	}

	addon, _ := addons.Get(db.DB, addonID)
	log.Printf("📦 Add-on registered from UI: %s (id=%d, token=%.16s…)", req.Name, addonID, req.Token)
	if s := auth.GetSessionFromContext(r); s != nil {
		audit.LogEvent(db.DB, r, s.UserID, s.Username, "addon_create", "addon", fmt.Sprintf("%d", addonID), req.Name, "success")
	}

	w.WriteHeader(http.StatusCreated)
	JSONResponse(w, map[string]interface{}{
		"addon": addon,
		"token": req.Token,
	})
}

// ─── Add-on Self-Registration (Programmatic) ─────────────────────────────

// ConnectAddon allows an add-on to submit its manifest using a registration
// token. The token must have been previously bound to an add-on via the
// admin UI flow (POST /api/addons/register).
//
// This endpoint is NOT behind the user session middleware — it authenticates
// via the addon registration token in the Authorization header.
//
// POST /api/addons/connect
func ConnectAddon(w http.ResponseWriter, r *http.Request) {
	// Extract Bearer token.
	authHeader := r.Header.Get("Authorization")
	if !strings.HasPrefix(authHeader, "Bearer ") {
		JSONError(w, "Missing or invalid Authorization header", http.StatusUnauthorized)
		return
	}
	token := strings.TrimPrefix(authHeader, "Bearer ")

	// Look up the registration token.
	tok, err := addons.GetRegistrationToken(db.DB, token)
	if err != nil {
		log.Printf("❌ ConnectAddon — token lookup: %v", err)
		JSONError(w, "Failed to validate token", http.StatusInternalServerError)
		return
	}
	if tok == nil {
		JSONError(w, "Invalid or expired token", http.StatusUnauthorized)
		return
	}
	if tok.UsedByAddonID == nil {
		// Token exists but hasn't been bound to an addon yet (admin hasn't
		// finished the "Register Add-on" step in the UI). Tell the addon to retry.
		JSONError(w, "Token not yet bound to an add-on — complete registration in the Vigil UI first", http.StatusPreconditionFailed)
		return
	}

	// Parse the manifest from the request body.
	var req struct {
		ManifestJSON json.RawMessage `json:"manifest"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		JSONError(w, "Invalid JSON", http.StatusBadRequest)
		return
	}
	if len(req.ManifestJSON) == 0 {
		JSONError(w, "manifest is required", http.StatusBadRequest)
		return
	}

	manifest, err := addons.ValidateManifest(req.ManifestJSON)
	if err != nil {
		JSONError(w, fmt.Sprintf("Invalid manifest: %v", err), http.StatusBadRequest)
		return
	}

	// Update the addon's manifest and mark it online.
	addonID := *tok.UsedByAddonID

	// Check for version change before updating.
	oldAddon, _ := addons.Get(db.DB, addonID)
	var versionChanged bool
	if oldAddon != nil && oldAddon.Version != "" && oldAddon.Version != "0.0.0" && oldAddon.Version != manifest.Version {
		versionChanged = true
		log.Printf("📦 Add-on %s updated: v%s → v%s (id=%d)", manifest.Name, oldAddon.Version, manifest.Version, addonID)
	}

	if err := addons.UpdateManifest(db.DB, addonID, manifest.Version,
		manifest.Description, string(req.ManifestJSON)); err != nil {
		log.Printf("❌ ConnectAddon — update manifest: %v", err)
		JSONError(w, "Failed to update add-on manifest", http.StatusInternalServerError)
		return
	}

	addon, _ := addons.Get(db.DB, addonID)
	log.Printf("📦 Add-on connected: %s v%s (id=%d)", manifest.Name, manifest.Version, addonID)

	// Send version-change notification via telemetry if the version changed.
	if versionChanged && TelemetryBroker != nil {
		TelemetryBroker.Publish(addons.TelemetryEvent{
			AddonID: addonID,
			Type:    "notification",
			Payload: json.RawMessage(fmt.Sprintf(`{"message":"Add-on %s updated to v%s","severity":"info"}`, manifest.Name, manifest.Version)),
		})
	}

	resp := map[string]interface{}{
		"addon_id":   addonID,
		"session_id": tok.Token[:16],
		"addon":      addon,
	}
	if versionChanged && oldAddon != nil {
		resp["previous_version"] = oldAddon.Version
	}
	JSONResponse(w, resp)
}

// ─── Add-on Token CRUD ───────────────────────────────────────────────────

// CreateAddonToken generates a new registration token for an add-on.
// Tokens expire after 1 hour by default.
// POST /api/addons/tokens
func CreateAddonToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	json.NewDecoder(r.Body).Decode(&req)

	if req.Name != "" {
		if err := validate.Name(req.Name, 128); err != nil {
			JSONError(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	expiry := 1 * time.Hour
	tok, err := addons.CreateRegistrationToken(db.DB, req.Name, &expiry)
	if err != nil {
		log.Printf("❌ Create addon token: %v", err)
		JSONError(w, "Failed to create token", http.StatusInternalServerError)
		return
	}

	log.Printf("🔑 Add-on registration token created: %.16s… expires=%v (name=%q)", tok.Token, tok.ExpiresAt, tok.Name)
	if s := auth.GetSessionFromContext(r); s != nil {
		audit.LogEvent(db.DB, r, s.UserID, s.Username, "addon_token_create", "addon_token", "", tok.Name, "success")
	}
	w.WriteHeader(http.StatusCreated)
	JSONResponse(w, tok)
}

// ListAddonTokens returns all add-on registration tokens.
// Full token values are masked — only the first 16 hex chars are returned.
// GET /api/addons/tokens
func ListAddonTokens(w http.ResponseWriter, r *http.Request) {
	tokens, err := addons.ListRegistrationTokens(db.DB)
	if err != nil {
		log.Printf("❌ List addon tokens: %v", err)
		JSONError(w, "Failed to list tokens", http.StatusInternalServerError)
		return
	}
	if tokens == nil {
		tokens = []addons.RegistrationToken{}
	}

	// Mask all tokens — never expose full token values via the list endpoint.
	// Users can only see a token's full value at the moment it is rotated.
	for i := range tokens {
		if len(tokens[i].Token) > 16 {
			tokens[i].Token = tokens[i].Token[:16] + "…"
		}
	}

	JSONResponse(w, map[string]interface{}{"tokens": tokens})
}

// DeleteAddonToken removes a registration token.
// DELETE /api/addons/tokens/{id}
func DeleteAddonToken(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		JSONError(w, "Invalid token ID", http.StatusBadRequest)
		return
	}

	if err := addons.DeleteRegistrationToken(db.DB, id); err != nil {
		log.Printf("❌ Delete addon token: %v", err)
		JSONError(w, "Failed to delete token", http.StatusInternalServerError)
		return
	}
	if s := auth.GetSessionFromContext(r); s != nil {
		audit.LogEvent(db.DB, r, s.UserID, s.Username, "addon_token_delete", "addon_token", fmt.Sprintf("%d", id), "", "success")
	}
	JSONResponse(w, map[string]string{"status": "deleted"})
}

// RotateAddonToken generates a new token for a connected add-on.
// POST /api/addons/{id}/rotate-token
func RotateAddonToken(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		JSONError(w, "Invalid add-on ID", http.StatusBadRequest)
		return
	}

	addon, _ := addons.Get(db.DB, id)
	if addon == nil {
		JSONError(w, "Add-on not found", http.StatusNotFound)
		return
	}

	tok, err := addons.RotateAddonToken(db.DB, id)
	if err != nil {
		log.Printf("❌ Rotate addon token: %v", err)
		JSONError(w, "Failed to rotate token", http.StatusInternalServerError)
		return
	}

	log.Printf("🔑 Add-on token rotated: %s (id=%d, token=%.16s…)", addon.Name, id, tok.Token)
	if s := auth.GetSessionFromContext(r); s != nil {
		audit.LogEvent(db.DB, r, s.UserID, s.Username, "addon_token_rotate", "addon", fmt.Sprintf("%d", id), addon.Name, "success")
	}
	JSONResponse(w, map[string]string{"token": tok.Token})
}

// ─── SSE Telemetry Stream ────────────────────────────────────────────────

// AddonTelemetrySSE streams telemetry events for a specific add-on.
// GET /api/addons/{id}/telemetry
func AddonTelemetrySSE(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		JSONError(w, "Invalid add-on ID", http.StatusBadRequest)
		return
	}

	addon, _ := addons.Get(db.DB, id)
	if addon == nil {
		JSONError(w, "Add-on not found", http.StatusNotFound)
		return
	}

	if TelemetryBroker == nil {
		JSONError(w, "Telemetry not available", http.StatusServiceUnavailable)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		JSONError(w, "Streaming not supported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // Nginx buffering bypass

	ch := TelemetryBroker.Subscribe(id)
	defer TelemetryBroker.Unsubscribe(id, ch)

	// Send initial connection event
	fmt.Fprintf(w, "event: connected\ndata: {\"addon_id\":%d}\n\n", id)
	flusher.Flush()

	ctx := r.Context()
	for {
		select {
		case evt, ok := <-ch:
			if !ok {
				return
			}
			data, err := json.Marshal(evt)
			if err != nil {
				continue
			}
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", evt.Type, data)
			flusher.Flush()

		case <-ctx.Done():
			return
		}
	}
}

// ─── Addon Proxy ─────────────────────────────────────────────────────────

// ProxyAddonRequest proxies a request to the add-on's own API.
// This allows the frontend to interact with addon APIs without CORS issues.
// GET/DELETE /api/addons/{id}/proxy?path=/api/deploy-info
//
// Security: The target URL is constructed from the addon's registered URL
// (stored by an admin) combined with an allowlisted API path. Only paths
// starting with "/api/" are permitted to prevent path traversal.
// ─── Form Action Proxy ────────────────────────────────────────────────

// ExecuteAddonAction handles POST /api/addons/{id}/action.
// It receives form submissions from the UI and proxies them to the addon's API.
func ExecuteAddonAction(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		JSONError(w, "Invalid add-on ID", http.StatusBadRequest)
		return
	}

	// Read request body with size limit.
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20)) // 1 MB
	if err != nil {
		JSONError(w, "Failed to read request body", http.StatusBadRequest)
		return
	}

	var req struct {
		ComponentID string                 `json:"component_id"`
		Action      string                 `json:"action"`
		Data        map[string]interface{} `json:"data"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		JSONError(w, "Invalid JSON payload", http.StatusBadRequest)
		return
	}
	if req.Action == "" {
		JSONError(w, "action is required", http.StatusBadRequest)
		return
	}

	// Validate action contains only safe characters (alphanumeric, hyphens, underscores).
	for _, c := range req.Action {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			JSONError(w, "invalid action name", http.StatusBadRequest)
			return
		}
	}

	addon, err := addons.Get(db.DB, id)
	if err != nil {
		log.Printf("❌ Action addon lookup: %v", err)
		JSONError(w, "Failed to look up add-on", http.StatusInternalServerError)
		return
	}
	if addon == nil {
		JSONError(w, "Add-on not found", http.StatusNotFound)
		return
	}
	if !addon.Enabled {
		JSONError(w, "Add-on is disabled", http.StatusForbidden)
		return
	}
	if addon.URL == "" {
		JSONError(w, "Add-on has no URL configured", http.StatusBadRequest)
		return
	}

	// Strip internal-only fields before forwarding.
	delete(req.Data, "_password")
	delete(req.Data, "confirm_destructive")

	sanitizedURL, err := buildAddonURL(addon.URL, "/api/"+req.Action, "")
	if err != nil {
		JSONError(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Marshal form data as the request body to the addon.
	dataBody, err := json.Marshal(req.Data)
	if err != nil {
		JSONError(w, "failed to encode form data", http.StatusInternalServerError)
		return
	}

	proxyReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, sanitizedURL, strings.NewReader(string(dataBody))) // #nosec G704 -- URL validated via buildAddonURL (scheme whitelist + ParseRequestURI)
	if err != nil {
		JSONError(w, "failed to create proxy request", http.StatusInternalServerError)
		return
	}
	proxyReq.Header.Set("Content-Type", "application/json")
	// Authenticate to the add-on the same way ProxyAddonRequest does.
	if token, err := addons.GetRegistrationTokenByAddonID(db.DB, id); err != nil {
		log.Printf("⚠️  Action proxy to addon %d: token lookup: %v", id, err)
	} else if token != "" {
		proxyReq.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := addonClient.Do(proxyReq) // #nosec G107 G704 -- URL validated via buildAddonURL (scheme whitelist + ParseRequestURI)
	if err != nil {
		log.Printf("❌ Action proxy to addon %d: %v", id, err)
		JSONError(w, "Failed to reach add-on", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		JSONError(w, "Failed to read add-on response", http.StatusBadGateway)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	w.Write(respBody)
}

func ProxyAddonRequest(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		JSONError(w, "Invalid add-on ID", http.StatusBadRequest)
		return
	}

	path := r.URL.Query().Get("path")
	if path == "" || !strings.HasPrefix(path, "/api/") {
		JSONError(w, "path must start with /api/", http.StatusBadRequest)
		return
	}
	// Block path traversal attempts.
	if strings.Contains(path, "..") {
		JSONError(w, "invalid path", http.StatusBadRequest)
		return
	}

	addon, err := addons.Get(db.DB, id)
	if err != nil {
		log.Printf("❌ Proxy addon lookup: %v", err)
		JSONError(w, "Failed to look up add-on", http.StatusInternalServerError)
		return
	}
	if addon == nil {
		JSONError(w, "Add-on not found", http.StatusNotFound)
		return
	}
	if addon.URL == "" {
		JSONError(w, "Add-on has no URL configured", http.StatusBadRequest)
		return
	}

	// Validate and clean the user-supplied path, splitting off any query string.
	pathPart := path
	var queryPart string
	if idx := strings.IndexByte(path, '?'); idx != -1 {
		pathPart = path[:idx]
		queryPart = path[idx+1:]
	}
	cleanPath := stdpath.Clean(pathPart)
	if !strings.HasPrefix(cleanPath, "/api/") {
		JSONError(w, "path must start with /api/", http.StatusBadRequest)
		return
	}

	sanitizedURL, err := buildAddonURL(addon.URL, cleanPath, queryPart)
	if err != nil {
		JSONError(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Allow overriding the upstream method via ?method=DELETE (etc.)
	// so the frontend can issue DELETE/PUT through a GET/POST proxy route.
	upstreamMethod := r.Method
	if m := r.URL.Query().Get("method"); m != "" {
		upstreamMethod = strings.ToUpper(m)
	}

	// Forward request body for methods that carry a payload. DELETE is
	// included because some add-on endpoints (e.g. zfs-manager's delete
	// dataset / delete snapshot) require a JSON body with confirmation
	// fields. RFC 9110 allows DELETE to carry a body with no defined
	// semantics, and Go's http client forwards it unchanged.
	var bodyReader io.Reader
	if r.Body != nil && (upstreamMethod == http.MethodPost || upstreamMethod == http.MethodPut || upstreamMethod == http.MethodPatch || upstreamMethod == http.MethodDelete) {
		bodyReader = io.LimitReader(r.Body, 64*1024) // 64 KiB limit
	}

	req, err := http.NewRequestWithContext(r.Context(), upstreamMethod, sanitizedURL, bodyReader) // #nosec G704 -- URL validated via buildAddonURL (scheme whitelist + ParseRequestURI)
	if err != nil {
		JSONError(w, "failed to create proxy request", http.StatusInternalServerError)
		return
	}
	if bodyReader != nil {
		req.Header.Set("Content-Type", r.Header.Get("Content-Type"))
	}

	// Forward the registration token as a bearer credential so the add-on can
	// authenticate this call. Without this the add-on would have to accept
	// unauthenticated requests on its proxy path, allowing anyone with network
	// access to the add-on to bypass vigil-core entirely.
	if token, err := addons.GetRegistrationTokenByAddonID(db.DB, id); err != nil {
		log.Printf("⚠️  Proxy request to addon %d: token lookup: %v", id, err)
	} else if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := addonClient.Do(req) // #nosec G107 G704 -- URL validated: scheme whitelisted, host from admin-registered addon, path restricted to /api/*
	if err != nil {
		log.Printf("❌ Proxy request to addon %d: %v", id, err)
		JSONError(w, "Failed to reach add-on", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, io.LimitReader(resp.Body, 2*1024*1024)) // 2 MiB limit
}

// ─── Update Check ────────────────────────────────────────────────────────

// CheckAddonUpdates queries the container registry for newer image tags.
// It extracts the Docker image reference from the addon's manifest
// (deploy-wizard component) and checks for tags newer than the current one.
// GET /api/addons/{id}/check-updates
func CheckAddonUpdates(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		JSONError(w, "Invalid add-on ID", http.StatusBadRequest)
		return
	}

	addon, err := addons.Get(db.DB, id)
	if err != nil || addon == nil {
		JSONError(w, "Add-on not found", http.StatusNotFound)
		return
	}

	// Extract Docker image from manifest deploy-wizard config.
	image, currentTag := extractDockerImage(addon.ManifestJSON)
	if image == "" {
		JSONResponse(w, map[string]interface{}{
			"update_available": false,
			"message":          "No Docker image found in manifest",
		})
		return
	}

	// Query the container registry for available tags.
	tags, err := queryRegistryTags(r.Context(), image)
	if err != nil {
		log.Printf("⚠️  Registry tag check for %s: %v", image, err)
		JSONResponse(w, map[string]interface{}{
			"update_available": false,
			"current_tag":      currentTag,
			"image":            image,
			"error":            err.Error(),
		})
		return
	}

	// Find the latest semver tag.
	latestTag := findLatestTag(tags)

	// Compare against the addon's manifest version rather than the Docker
	// tag, since most manifests reference ":latest" which would always
	// differ from a semver tag. Only flag an update when the registry
	// version is strictly greater than the installed version.
	updateAvailable := false
	if latestTag != "" {
		if current, ok := parseSemverTag(addon.Version); ok {
			if latest, ok := parseSemverTag(latestTag); ok {
				updateAvailable = compareSemverTag(latest, current) > 0
			}
		}
	}

	JSONResponse(w, map[string]interface{}{
		"update_available": updateAvailable,
		"current_tag":      currentTag,
		"latest_tag":       latestTag,
		"image":            image,
		"current_version":  addon.Version,
	})
}

// extractDockerImage parses the manifest JSON and returns the Docker image
// and current tag. It checks the top-level docker_image field first (the hub's
// own image), then falls back to the first deploy-wizard component (agent image).
func extractDockerImage(manifestJSON string) (image, tag string) {
	var m addons.Manifest
	if err := json.Unmarshal([]byte(manifestJSON), &m); err != nil {
		return "", ""
	}

	// Prefer the manifest-level docker_image (the hub's own image).
	if m.DockerImage != "" {
		img, t := parseImageAndTag(m.DockerImage)
		if t == "" {
			t = "latest"
		}
		return img, t
	}

	// Fall back to the first deploy-wizard component's Docker image.
	for _, page := range m.Pages {
		for _, comp := range page.Components {
			if comp.Type != "deploy-wizard" || len(comp.Config) == 0 {
				continue
			}
			var cfg addons.DeployWizardConfig
			if err := json.Unmarshal(comp.Config, &cfg); err != nil {
				continue
			}
			if cfg.Docker != nil && cfg.Docker.Image != "" {
				t := cfg.Docker.DefaultTag
				if t == "" {
					t = "latest"
				}
				return cfg.Docker.Image, t
			}
		}
	}
	return "", ""
}

// parseImageAndTag splits "image:tag" into image and tag components.
func parseImageAndTag(ref string) (image, tag string) {
	// Find last colon that's not part of a port/registry
	idx := strings.LastIndex(ref, ":")
	if idx < 0 {
		return ref, ""
	}
	// If the part after the colon contains a slash, it's a port not a tag
	after := ref[idx+1:]
	if strings.Contains(after, "/") {
		return ref, ""
	}
	return ref[:idx], after
}

// queryRegistryTags fetches available tags from a container registry.
// Supports ghcr.io and Docker Hub via the OCI distribution API.
func queryRegistryTags(ctx context.Context, image string) ([]string, error) {
	// Parse image into registry + repository
	registry, repo := parseImageRef(image)

	var tagsURL string
	switch {
	case strings.Contains(registry, "ghcr.io"):
		tagsURL = fmt.Sprintf("https://ghcr.io/v2/%s/tags/list", repo)
	case registry == "docker.io" || registry == "":
		// Docker Hub
		if !strings.Contains(repo, "/") {
			repo = "library/" + repo
		}
		tagsURL = fmt.Sprintf("https://registry-1.docker.io/v2/%s/tags/list", repo)
	default:
		tagsURL = fmt.Sprintf("https://%s/v2/%s/tags/list", registry, repo)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, tagsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}

	req.Header.Set("Accept", "application/json")

	// For ghcr.io, get a token (explicit or anonymous).
	if strings.Contains(registry, "ghcr.io") {
		if envToken := os.Getenv("GHCR_TOKEN"); envToken != "" {
			req.Header.Set("Authorization", "Bearer "+envToken)
		} else {
			// Obtain an anonymous pull token from ghcr.io
			tokenURL := fmt.Sprintf("https://ghcr.io/token?service=ghcr.io&scope=repository:%s:pull", repo)
			tokenReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, tokenURL, nil)
			tokenResp, err := registryClient.Do(tokenReq)
			if err == nil {
				defer tokenResp.Body.Close()
				var tokenData struct {
					Token string `json:"token"`
				}
				if json.NewDecoder(tokenResp.Body).Decode(&tokenData) == nil && tokenData.Token != "" {
					req.Header.Set("Authorization", "Bearer "+tokenData.Token)
				}
			}
		}
	}

	// For Docker Hub, we may need a token. Try anonymous first.
	if strings.Contains(registry, "docker.io") || registry == "" {
		// Get anonymous token for Docker Hub
		tokenURL := fmt.Sprintf("https://auth.docker.io/token?service=registry.docker.io&scope=repository:%s:pull", repo)
		tokenReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, tokenURL, nil)
		tokenResp, err := registryClient.Do(tokenReq)
		if err == nil {
			defer tokenResp.Body.Close()
			var tokenData struct {
				Token string `json:"token"`
			}
			if json.NewDecoder(tokenResp.Body).Decode(&tokenData) == nil && tokenData.Token != "" {
				req.Header.Set("Authorization", "Bearer "+tokenData.Token)
			}
		}
	}

	resp, err := registryClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching tags: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("registry returned %d", resp.StatusCode)
	}

	var result struct {
		Tags []string `json:"tags"`
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("decoding tags: %w", err)
	}

	return result.Tags, nil
}

// parseImageRef splits an image reference like "ghcr.io/org/repo" into
// registry ("ghcr.io") and repository ("org/repo").
func parseImageRef(image string) (registry, repo string) {
	// Remove tag if present
	if idx := strings.LastIndex(image, ":"); idx > 0 {
		image = image[:idx]
	}

	parts := strings.SplitN(image, "/", 2)
	if len(parts) == 1 {
		// e.g., "nginx" → Docker Hub library
		return "docker.io", parts[0]
	}

	// Check if first part looks like a registry (contains a dot or is localhost)
	if strings.Contains(parts[0], ".") || strings.Contains(parts[0], ":") || parts[0] == "localhost" {
		return parts[0], parts[1]
	}

	// e.g., "user/repo" → Docker Hub
	return "docker.io", image
}

type semverTag struct {
	major, minor, patch int
	original            string
}

func parseSemverTag(tag string) (semverTag, bool) {
	t := strings.TrimPrefix(tag, "v")
	var s semverTag
	n, _ := fmt.Sscanf(t, "%d.%d.%d", &s.major, &s.minor, &s.patch)
	if n >= 2 {
		s.original = tag
		return s, true
	}
	return semverTag{}, false
}

func compareSemverTag(a, b semverTag) int {
	if a.major != b.major {
		return a.major - b.major
	}
	if a.minor != b.minor {
		return a.minor - b.minor
	}
	return a.patch - b.patch
}

// findLatestTag returns the highest semver tag from the list, or empty if
// no semver tags are present. Non-semver tags are ignored.
func findLatestTag(tags []string) string {
	var best semverTag
	var found bool

	for _, tag := range tags {
		sv, ok := parseSemverTag(tag)
		if !ok {
			continue
		}
		if !found || compareSemverTag(sv, best) > 0 {
			best = sv
			found = true
		}
	}

	if !found {
		return ""
	}
	return best.original
}

// ─── Route Registration ──────────────────────────────────────────────────

// RegisterAddonRoutes registers all add-on API routes.
func RegisterAddonRoutes(mux *http.ServeMux, protect func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("POST /api/addons", protect(RegisterAddon))
	mux.HandleFunc("GET /api/addons", protect(ListAddons))
	mux.HandleFunc("GET /api/addons/{id}", protect(GetAddon))
	mux.HandleFunc("POST /api/addons/{id}/action", protect(ExecuteAddonAction))
	mux.HandleFunc("GET /api/addons/{id}/proxy", protect(ProxyAddonRequest))
	mux.HandleFunc("POST /api/addons/{id}/proxy", protect(ProxyAddonRequest))
	mux.HandleFunc("DELETE /api/addons/{id}", protect(DeregisterAddon))
	mux.HandleFunc("PUT /api/addons/{id}/enabled", protect(SetAddonEnabled))
	mux.HandleFunc("GET /api/addons/{id}/telemetry", protect(AddonTelemetrySSE))
	mux.HandleFunc("GET /api/addons/{id}/check-updates", protect(CheckAddonUpdates))
	mux.HandleFunc("POST /api/addons/{id}/rotate-token", protect(RotateAddonToken))

	// Admin UI registration flow
	mux.HandleFunc("POST /api/addons/register", protect(CreateAddonFromUI))

	// Token management
	mux.HandleFunc("POST /api/addons/tokens", protect(CreateAddonToken))
	mux.HandleFunc("GET /api/addons/tokens", protect(ListAddonTokens))
	mux.HandleFunc("DELETE /api/addons/tokens/{id}", protect(DeleteAddonToken))

	// Add-on self-registration — NOT behind protect (uses registration token auth)
	mux.HandleFunc("POST /api/addons/connect", ConnectAddon)

	// WebSocket telemetry ingestion — add-ons connect here to stream data
	if WebSocketHub != nil {
		mux.HandleFunc("GET /api/addons/ws", WebSocketHub.HandleConnection)
	}
}

// buildAddonURL constructs a validated proxy URL from the addon's registered
// base URL and the given API path. Returns an error if the base URL is
// malformed or uses an unsupported scheme.
func buildAddonURL(addonURL, apiPath, rawQuery string) (string, error) {
	baseURL, err := url.Parse(addonURL)
	if err != nil || (baseURL.Scheme != "http" && baseURL.Scheme != "https") {
		return "", fmt.Errorf("invalid addon URL")
	}

	proxyURL := url.URL{
		Scheme:   baseURL.Scheme,
		Host:     baseURL.Host,
		Path:     stdpath.Join(baseURL.Path, apiPath),
		RawQuery: rawQuery,
	}

	validated, err := url.ParseRequestURI(proxyURL.String())
	if err != nil {
		return "", fmt.Errorf("invalid proxy target URL")
	}
	if validated.Scheme != "http" && validated.Scheme != "https" {
		return "", fmt.Errorf("proxy target must use http or https scheme")
	}
	return validated.String(), nil
}
