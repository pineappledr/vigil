package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"vigil/internal/addons"
	"vigil/internal/agents"
	"vigil/internal/audit"
	"vigil/internal/auth"
	"vigil/internal/config"
	"vigil/internal/crypto"
	"vigil/internal/db"
	"vigil/internal/drivegroups"
	"vigil/internal/events"
	"vigil/internal/handlers"
	"vigil/internal/metrics"
	"vigil/internal/middleware"
	"vigil/internal/models"
	"vigil/internal/notify"
	"vigil/internal/settings"
	"vigil/internal/smart"
	"vigil/internal/wearout"
	"vigil/internal/zfs"
)

// version is set at build time via -ldflags
var version = "dev"

func main() {
	rotateKeys := flag.Bool("rotate-keys", false, "Rotate server Ed25519 keys and exit")
	flag.Parse()

	log.SetFlags(log.Ltime | log.Ldate)

	// Handle key rotation before anything else
	if *rotateKeys {
		cfg := config.Load()
		dataDir := filepath.Dir(cfg.DBPath)
		if dataDir == "." {
			if cwd, err := os.Getwd(); err == nil {
				dataDir = cwd
			}
		}
		keys, err := crypto.RotateKeys(dataDir)
		if err != nil {
			log.Fatalf("❌ Key rotation failed: %v", err)
		}
		fmt.Println("✅ Server keys rotated successfully.")
		fmt.Printf("   New public key: %s\n", keys.PublicKeyBase64())
		fmt.Printf("   Old keys backed up to %s/*.bak\n", dataDir)
		fmt.Println("\nNext steps:")
		fmt.Println("  1. Restart the Vigil server")
		fmt.Println("  2. Re-register all agents (vigil-agent register)")
		os.Exit(0)
	}

	log.Printf("🚀 Vigil Server v%s starting...", version)

	// Set version for handlers
	handlers.Version = version

	// Initialize version checker for update notifications
	handlers.VersionChecker = handlers.NewVersionHandler(version, "pineappledr", "vigil")

	cfg := config.Load()

	if err := db.Init(cfg.DBPath); err != nil {
		log.Fatalf("❌ Database error: %v", err)
	}
	defer db.DB.Close()
	log.Printf("✓ Database: %s", cfg.DBPath)

	// Initialise settings table (must run before anything that reads settings)
	if err := settings.InitSettingsTable(db.DB); err != nil {
		log.Printf("⚠️  Settings table warning: %v", err)
	}

	// Run SMART attributes migration
	if err := smart.MigrateSmartAttributes(db.DB); err != nil {
		log.Printf("⚠️  SMART migration warning: %v", err)
	}

	// Run extended schema migrations
	if err := db.MigrateSchemaExtensions(db.DB); err != nil {
		log.Printf("⚠️  Schema migration warning: %v", err)
	}
	if err := zfs.MergeScrubHistory(db.DB); err != nil {
		log.Printf("⚠️  Scrub history merge warning: %v", err)
	}

	// Run agent authentication migration
	if err := agents.Migrate(db.DB); err != nil {
		log.Printf("⚠️  Agent auth migration warning: %v", err)
	}

	// Run wearout tables migration
	if err := wearout.MigrateWearoutTables(db.DB); err != nil {
		log.Printf("⚠️  Wearout migration warning: %v", err)
	}

	// Run add-on registry migration
	if err := addons.Migrate(db.DB); err != nil {
		log.Printf("⚠️  Add-on migration warning: %v", err)
	}

	// Run notification services migration
	if err := notify.Migrate(db.DB); err != nil {
		log.Printf("⚠️  Notification migration warning: %v", err)
	}

	// Run drive groups migration
	if err := drivegroups.Migrate(db.DB); err != nil {
		log.Printf("⚠️  Drive groups migration warning: %v", err)
	}

	// Load or generate server Ed25519 key pair
	dataDir := filepath.Dir(cfg.DBPath)
	if dataDir == "." {
		if cwd, err := os.Getwd(); err == nil {
			dataDir = cwd
		}
	}
	keys, err := crypto.LoadOrGenerate(dataDir)
	if err != nil {
		log.Fatalf("❌ Failed to initialise server keys: %v", err)
	}
	handlers.ServerKeys = keys
	handlers.BackupDir = filepath.Join(dataDir, "backups")
	log.Printf("✓ Server keys: %s", filepath.Join(dataDir, "vigil.key"))

	// Auth initialisation
	if cfg.AuthEnabled {
		auth.CreateDefaultAdmin(cfg)
		log.Printf("✓ Authentication: enabled")
	} else {
		log.Printf("⚠️  Authentication: disabled (set AUTH_ENABLED=true to enable)")
	}
	switch n := len(cfg.MetricsToken); {
	case n == 0:
		log.Printf("✓ Prometheus metrics: disabled (set VIGIL_METRICS_TOKEN to enable /metrics)")
	case n < handlers.MinMetricsTokenLength:
		log.Printf("⚠️  Prometheus metrics: disabled, VIGIL_METRICS_TOKEN is shorter than %d characters", handlers.MinMetricsTokenLength)
	default:
		log.Printf("✓ Prometheus metrics: enabled at /metrics (bearer token)")
	}
	auth.CleanupExpiredSessions()
	agents.CleanupExpiredAgentSessions(db.DB)
	// Run the startup retention sweep in the background. On a large/overdue DB
	// the cleanup DELETEs (and the VACUUM) can take minutes; doing it inline
	// would block ListenAndServe and leave the server stuck "starting".
	go runRetentionSweep()

	// Periodic cleanup (sessions, data retention, backups)
	go func() {
		var lastBackupUnix int64
		ticker := time.NewTicker(1 * time.Hour)
		for range ticker.C {
			auth.CleanupExpiredSessions()
			agents.CleanupExpiredAgentSessions(db.DB)
			runRetentionSweep()
			handlers.RunScheduledBackup(&lastBackupUnix)
		}
	}()

	// Periodic update checking (every 12 hours)
	go func() {
		// Check immediately on startup
		if handlers.VersionChecker != nil {
			log.Printf("🔄 Checking for updates...")
			// The checker has internal caching, so frequent checks from clients won't hit GitHub API
			handlers.VersionChecker.SetCacheTTL(12 * time.Hour)
			info, err := handlers.VersionChecker.Check()
			if err != nil {
				log.Printf("⚠️  Update check failed: %v", err)
			} else if info.UpdateAvailable {
				log.Printf("📦 Update available: v%s → v%s", info.CurrentVersion, info.LatestVersion)
			} else {
				log.Printf("✓ Running latest version: v%s", info.CurrentVersion)
			}
		}

		// Then check every 12 hours
		ticker := time.NewTicker(12 * time.Hour)
		for range ticker.C {
			if handlers.VersionChecker != nil {
				log.Printf("🔄 Checking for updates...")
				info, err := handlers.VersionChecker.Check()
				if err != nil {
					log.Printf("⚠️  Update check failed: %v", err)
				} else if info.UpdateAvailable {
					log.Printf("📦 Update available: v%s → v%s", info.CurrentVersion, info.LatestVersion)
				} else {
					log.Printf("✓ Running latest version: v%s", info.CurrentVersion)
				}
			}
		}
	}()

	// Add-on runtime: event bus, telemetry broker, websocket hub, heartbeat monitor
	eventBus := events.NewBus()
	handlers.EventBus = eventBus
	broker := addons.NewTelemetryBroker()
	handlers.TelemetryBroker = broker
	handlers.WebSocketHub = addons.NewWebSocketHub(db.DB, eventBus, broker)
	hbm := addons.NewHeartbeatMonitor(db.DB, eventBus, 1*time.Minute, 3)
	hbm.Start()
	defer hbm.Stop()

	// Reminders for drives with acknowledged SMART error counters: known
	// problems are silent, but not forgotten.
	go func() {
		ticker := time.NewTicker(1 * time.Hour)
		for range ticker.C {
			days := settings.GetInt(db.DB, "alerts", "acknowledged_reminder_days", 180)
			if n := smart.RunBaselineReminders(db.DB, eventBus, time.Now(), days); n > 0 {
				log.Printf("🔔 Sent %d acknowledged-drive reminder(s)", n)
			}
		}
	}()

	// Initialize metrics collector
	m := metrics.New()
	handlers.Metrics = m
	handlers.DBPath = cfg.DBPath

	// Sync event rules so existing services pick up newly added event types.
	if err := notify.SyncEventRules(db.DB, events.AllEventTypeMeta); err != nil {
		log.Printf("⚠️  Failed to sync event rules: %v", err)
	}

	// Wire notification dispatch to event bus
	dispatcher := notify.NewDispatcher(db.DB, eventBus, nil)
	dispatcher.OnSent = func() { m.NotificationsSent.Add(1) }
	dispatcher.OnFailed = func() { m.NotificationsFailed.Add(1) }
	dispatcher.Start()
	defer dispatcher.Stop()

	mux := setupRoutes(cfg)
	handler := middleware.MaxBodySize(1<<20, middleware.RequestID(middleware.Logging(middleware.CORS(middleware.CSRFCheck(mux)))))

	server := &http.Server{
		Addr:         ":" + cfg.Port,
		Handler:      handler,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	go gracefulShutdown(server)

	log.Printf("✓ Listening on port %s", cfg.Port)
	log.Printf("🌐 Dashboard: http://localhost:%s", cfg.Port)

	if err := server.ListenAndServe(); err != http.ErrServerClosed {
		log.Fatalf("❌ Server error: %v", err)
	}

	log.Println("👋 Server stopped")
}

// lastVacuum tracks when the DB was last VACUUMed. Retention DELETEs free
// pages inside the SQLite file but do not shrink it on disk; without a periodic
// VACUUM the file grows unbounded (observed: vigil.db at ~5.8 GB while retention
// was working). VACUUM is heavy and briefly locks the DB, so it runs at most
// once per vacuumInterval, not every hourly sweep.
var lastVacuum time.Time

const vacuumInterval = 24 * time.Hour

// runRetentionSweep applies all configured data-retention policies once.
// Each *_days setting of 0 means "keep forever" and is skipped by the
// underlying cleanup functions. Called on startup and hourly thereafter.
func runRetentionSweep() {
	if err := notify.PurgeOldHistory(db.DB, settings.GetInt(db.DB, "retention", "notification_history_days", 90)); err != nil {
		log.Printf("⚠️  Notification history purge: %v", err)
	}

	// Default 15d: smart_attributes is by far the heaviest table (one row per
	// attribute per disk per poll). On a multi-host install 90d reached ~20M
	// rows / multi-GB; SMART history older than ~2 weeks has little diagnostic
	// value (recent trend + the drive's own cumulative counters suffice).
	if deleted, err := smart.CleanupOldSmartData(db.DB, settings.GetInt(db.DB, "retention", "smart_data_days", 15)); err != nil {
		log.Printf("⚠️  SMART/temperature data cleanup: %v", err)
	} else if deleted > 0 {
		log.Printf("🧹 SMART/temperature data cleanup: removed %d old records", deleted)
	}

	// wearout_history gets one row per drive per report and the trend regression
	// reads 365 days of it on every report; keep it bounded (downsample to one
	// row per drive per hour after a day, drop rows past the trend window).
	wearoutDays := settings.GetInt(db.DB, "retention", "wearout_history_days", 365)
	wearoutFullHours := settings.GetInt(db.DB, "retention", "wearout_full_resolution_hours", 24)
	if deleted, err := wearout.PruneHistory(db.DB, wearoutDays, time.Duration(wearoutFullHours)*time.Hour); err != nil {
		log.Printf("⚠️  Wearout history cleanup: %v", err)
	} else if deleted > 0 {
		log.Printf("🧹 Wearout history cleanup: removed %d old records", deleted)
	}

	if deleted, err := handlers.CleanupOldReportsByAge(settings.GetInt(db.DB, "retention", "report_history_days", 90)); err != nil {
		log.Printf("⚠️  Report age cleanup: %v", err)
	} else if deleted > 0 {
		log.Printf("🧹 Report age cleanup: removed %d old records", deleted)
	}

	if deleted, err := audit.PurgeOld(db.DB, settings.GetInt(db.DB, "retention", "audit_log_days", 90)); err != nil {
		log.Printf("⚠️  Audit log cleanup: %v", err)
	} else if deleted > 0 {
		log.Printf("🧹 Audit log cleanup: removed %d old entries", deleted)
	}

	addonDays := settings.GetInt(db.DB, "retention", "addon_data_days", 0)
	if deleted, err := addons.PurgeStale(db.DB, addonDays); err != nil {
		log.Printf("⚠️  Stale add-on cleanup: %v", err)
	} else if deleted > 0 {
		log.Printf("🧹 Stale add-on cleanup: removed %d add-on(s) offline > %dd", deleted, addonDays)
	}

	// Count-based per-host report cap (independent of the age-based policy).
	if limit := settings.GetInt(db.DB, "retention", "host_history_limit", 50); limit > 0 {
		if deleted, err := handlers.CleanupOldReports(limit); err != nil {
			log.Printf("⚠️  Report count cleanup: %v", err)
		} else if deleted > 0 {
			log.Printf("🧹 Report count cleanup: removed %d old records", deleted)
		}
	}

	// Reclaim disk space from the pages freed by the deletes above. SQLite keeps
	// freed pages inside the file unless VACUUMed (auto_vacuum is off here), so the
	// file only ever grows. Throttled to once/day — VACUUM rewrites the whole file
	// and takes a brief exclusive lock. Set retention.vacuum_enabled=0 to disable.
	if settings.GetInt(db.DB, "retention", "vacuum_enabled", 1) > 0 &&
		time.Since(lastVacuum) >= vacuumInterval {
		start := time.Now()
		if _, err := db.DB.Exec("VACUUM"); err != nil {
			log.Printf("⚠️  DB VACUUM: %v", err)
		} else {
			lastVacuum = time.Now()
			log.Printf("🧹 DB VACUUM completed in %s", time.Since(start).Round(time.Millisecond))
		}
	}
}

func setupRoutes(cfg models.Config) *http.ServeMux {
	mux := http.NewServeMux()
	protect := func(h http.HandlerFunc) http.HandlerFunc {
		return auth.Middleware(cfg, h)
	}

	// Rate limiters for public auth endpoints
	loginLimiter := middleware.NewRateLimiter(5, time.Minute)
	agentLimiter := middleware.NewRateLimiter(10, time.Minute)

	// Public endpoints
	mux.HandleFunc("GET /health", handlers.Health)
	mux.HandleFunc("GET /api/version", handlers.GetVersion)
	// Resumen agregado SIN auth, para el widget customapi de Homepage (que no
	// sabe hacer el login por cookie de Vigil). Sólo cuenta: ni hostnames, ni
	// seriales, ni modelos. Ver internal/handlers/summary.go.
	mux.HandleFunc("GET /api/summary", handlers.GetSummary)
	mux.HandleFunc("GET /api/version/check", handlers.VersionChecker.CheckVersion)
	mux.HandleFunc("GET /api/auth/status", auth.Status(cfg))

	// Prometheus scrape endpoint. Not behind protect(): it has its own static
	// bearer token (VIGIL_METRICS_TOKEN) and answers 404 while that is unset.
	// A specific pattern, so it wins over the "/" SPA catch-all below.
	mux.HandleFunc("GET /metrics", handlers.PrometheusMetrics(cfg.MetricsToken))

	// Auth endpoints (rate limited)
	mux.HandleFunc("POST /api/auth/login", loginLimiter.Limit(auth.Login(cfg)))
	mux.HandleFunc("POST /api/auth/logout", auth.Logout)

	// ─── Agent authentication (public, rate limited) ─────────────────────
	mux.HandleFunc("GET /api/v1/server/pubkey", handlers.GetServerPublicKey)
	mux.HandleFunc("POST /api/v1/agents/register", agentLimiter.Limit(handlers.RegisterAgent))
	mux.HandleFunc("POST /api/v1/agents/auth", agentLimiter.Limit(handlers.AuthAgent))

	// Agent report endpoint — requires valid agent session token
	mux.HandleFunc("POST /api/report", handlers.Report)

	// ─── Agent management (admin-protected) ───────────────────────────────
	mux.HandleFunc("GET /api/v1/agents", protect(handlers.ListAgents))
	mux.HandleFunc("DELETE /api/v1/agents/{id}", protect(handlers.DeleteRegisteredAgent))
	mux.HandleFunc("POST /api/v1/agents/{hostname}/identify", protect(handlers.IdentifyDrive))
	mux.HandleFunc("POST /api/v1/tokens", protect(handlers.CreateToken))
	mux.HandleFunc("GET /api/v1/tokens", protect(handlers.ListTokens))
	mux.HandleFunc("DELETE /api/v1/tokens/{id}", protect(handlers.DeleteToken))

	// Protected endpoints
	mux.HandleFunc("GET /api/history", protect(handlers.History))
	mux.HandleFunc("GET /api/hosts", protect(handlers.Hosts))
	mux.HandleFunc("DELETE /api/hosts/{hostname}", protect(handlers.DeleteHost))
	mux.HandleFunc("GET /api/hosts/{hostname}/history", protect(handlers.HostHistory))

	// Alias endpoints
	mux.HandleFunc("GET /api/aliases", protect(handlers.GetAliases))
	mux.HandleFunc("POST /api/aliases", protect(handlers.SetAlias))
	mux.HandleFunc("DELETE /api/aliases/{id}", protect(handlers.DeleteAlias))
	mux.HandleFunc("GET /api/baselines", protect(handlers.GetBaselines))
	mux.HandleFunc("POST /api/baselines", protect(handlers.AcknowledgeBaseline))
	mux.HandleFunc("DELETE /api/baselines", protect(handlers.ClearBaseline))

	// User endpoints
	mux.HandleFunc("GET /api/users/me", protect(auth.GetCurrentUser))
	mux.HandleFunc("POST /api/users/password", protect(auth.ChangePassword))
	mux.HandleFunc("POST /api/users/username", protect(auth.ChangeUsername))

	// ─── SMART Attributes API ─────────────────────────────────────────────
	mux.HandleFunc("GET /api/smart/attributes", protect(handlers.GetSmartAttributes))
	mux.HandleFunc("GET /api/smart/attributes/history", protect(handlers.GetSmartAttributeHistory))
	mux.HandleFunc("GET /api/smart/attributes/trend", protect(handlers.GetSmartAttributeTrend))
	mux.HandleFunc("GET /api/smart/health/summary", protect(handlers.GetDriveHealthSummary))
	mux.HandleFunc("GET /api/smart/health/all", protect(handlers.GetAllDrivesHealthSummary))
	mux.HandleFunc("GET /api/smart/health/issues", protect(handlers.GetDrivesWithIssues))
	mux.HandleFunc("GET /api/smart/critical-attributes", protect(handlers.GetCriticalAttributes))
	mux.HandleFunc("GET /api/smart/temperature/history", protect(handlers.GetTemperatureHistory))
	mux.HandleFunc("POST /api/smart/cleanup", protect(handlers.CleanupOldSmartData))

	// ─── ZFS Endpoints ────────────────────────────────────────────────────
	handlers.RegisterZFSRoutes(mux, protect)

	// ─── Wearout Endpoints ───────────────────────────────────────────────
	handlers.RegisterWearoutRoutes(mux, protect)

	// ─── Add-on Endpoints ────────────────────────────────────────────────
	handlers.RegisterAddonRoutes(mux, protect)

	// ─── Health & Report Endpoints ──────────────────────────────────────
	handlers.RegisterHealthRoutes(mux, protect)
	handlers.RegisterReportRoutes(mux, protect)

	// ─── Notification Endpoints ──────────────────────────────────────────
	handlers.RegisterNotificationRoutes(mux, protect)

	// ─── Settings Endpoints ──────────────────────────────────────────────
	handlers.RegisterSettingsRoutes(mux, protect)

	// ─── Backup Endpoints ────────────────────────────────────────────────
	handlers.RegisterBackupRoutes(mux, protect)

	// ─── Stats Endpoints ─────────────────────────────────────────────────
	handlers.RegisterStatsRoutes(mux, protect)

	// ─── Drive Group Endpoints ───────────────────────────────────────────
	handlers.RegisterDriveGroupRoutes(mux, protect)

	// Static files
	mux.HandleFunc("/", handlers.StaticFiles(cfg))

	return mux
}

func gracefulShutdown(server *http.Server) {
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	<-sigChan

	log.Println("\n⏹️  Shutting down server...")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := server.Shutdown(ctx); err != nil {
		log.Printf("⚠️  Shutdown error: %v", err)
	}
}
