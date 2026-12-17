package handlers

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"vigil/internal/addons"
	"vigil/internal/db"
)

// The form-action proxy must authenticate to the add-on exactly like the
// generic proxy does: add-ons gate their write routes on the registration
// token, so an action sent without it is rejected.
func TestExecuteAddonAction_ForwardsRegistrationToken(t *testing.T) {
	if err := db.Init(filepath.Join(t.TempDir(), "t.db")); err != nil {
		t.Fatal(err)
	}
	if err := addons.Migrate(db.DB); err != nil {
		t.Fatal(err)
	}

	var gotAuth, gotPath, gotBody string
	addon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"forwarded"}`))
	}))
	defer addon.Close()

	id, err := addons.RegisterWithURL(db.DB, "snapraid", addon.URL)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := addons.CreateRegistrationToken(db.DB, "snapraid", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := addons.ConsumeRegistrationToken(db.DB, tok.Token, id); err != nil {
		t.Fatal(err)
	}

	body := `{"component_id":"schedule-config","action":"config","data":{"agent_id":"Jarvis","scrub_plan":"2"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/addons/x/action", strings.NewReader(body))
	req.SetPathValue("id", strconv.FormatInt(id, 10))
	rec := httptest.NewRecorder()
	ExecuteAddonAction(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	if gotPath != "/api/config" || gotBody != `{"agent_id":"Jarvis","scrub_plan":"2"}` {
		t.Errorf("addon got path %q body %s", gotPath, gotBody)
	}
	if gotAuth != "Bearer "+tok.Token {
		t.Errorf("Authorization = %q, want the registration token", gotAuth)
	}
}

// An add-on with no bound registration token gets no Authorization header
// (and the action is still forwarded), exactly as before this change.
func TestExecuteAddonAction_NoTokenNoHeader(t *testing.T) {
	if err := db.Init(filepath.Join(t.TempDir(), "t.db")); err != nil {
		t.Fatal(err)
	}
	if err := addons.Migrate(db.DB); err != nil {
		t.Fatal(err)
	}

	called, gotAuth := false, "unset"
	addon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called, gotAuth = true, r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer addon.Close()

	id, err := addons.RegisterWithURL(db.DB, "third-party", addon.URL)
	if err != nil {
		t.Fatal(err)
	}

	body := `{"component_id":"c","action":"config","data":{"k":"v"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/addons/x/action", strings.NewReader(body))
	req.SetPathValue("id", strconv.FormatInt(id, 10))
	rec := httptest.NewRecorder()
	ExecuteAddonAction(rec, req)

	if !called || rec.Code != http.StatusOK {
		t.Fatalf("called=%v status=%d body %s", called, rec.Code, rec.Body.String())
	}
	if gotAuth != "" {
		t.Errorf("Authorization = %q, want none for an add-on without a token", gotAuth)
	}
}
