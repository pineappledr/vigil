package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"vigil/internal/db"
	"vigil/internal/settings"
)

// The UI colours "Last scrub" with this value, so both views must carry the setting.
func TestZFSPools_ReturnScrubOverdueSetting(t *testing.T) {
	if err := db.Init(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatal(err)
	}
	if err := db.MigrateSchemaExtensions(db.DB); err != nil {
		t.Fatal(err)
	}
	for _, col := range []string{"compress_ratio REAL DEFAULT 1.0", "scan_speed INTEGER DEFAULT 0",
		"scan_errors INTEGER DEFAULT 0", "scan_time_remaining INTEGER DEFAULT 0"} {
		db.DB.Exec("ALTER TABLE zfs_pools ADD COLUMN " + col)
	}
	if err := settings.InitSettingsTable(db.DB); err != nil {
		t.Fatal(err)
	}
	if err := settings.UpdateSetting(db.DB, "zfs", "scrub_overdue_days", "35"); err != nil {
		t.Fatal(err)
	}
	ProcessZFSFromReport("brain", map[string]interface{}{"zfs": map[string]interface{}{
		"zfs_available": true, "pools": []map[string]interface{}{{"name": "Storage", "health": "ONLINE"}}}})

	mux := http.NewServeMux()
	RegisterZFSRoutes(mux, func(h http.HandlerFunc) http.HandlerFunc { return h })
	get := func(path string, into any) {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if err := json.Unmarshal(w.Body.Bytes(), into); err != nil {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	var list []map[string]any
	var detail map[string]any
	get("/api/zfs/pools", &list)
	get("/api/zfs/pools/brain/Storage", &detail)
	if len(list) != 1 || list[0]["scrub_overdue_days"] != 35.0 {
		t.Errorf("list: %v", list)
	}
	if detail["scrub_overdue_days"] != 35.0 {
		t.Errorf("detail: %v", detail["scrub_overdue_days"])
	}
}
