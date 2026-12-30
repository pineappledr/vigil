package handlers

import (
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"time"

	"vigil/internal/db"
	"vigil/internal/zfs"
)

// ZFSPoolWithCount extends ZFSPool with device count for list views
type ZFSPoolWithCount struct {
	zfs.ZFSPool
	DeviceCount        int `json:"device_count"`
	DaysSinceLastScrub int `json:"days_since_last_scrub"`
	ScrubOverdueDays   int `json:"scrub_overdue_days"`
}

// ─── ZFS Pool Endpoints ──────────────────────────────────────────────────────

// ZFSPools returns all ZFS pools with device counts
// GET /api/zfs/pools
// GET /api/zfs/pools?hostname=server1
func ZFSPools(w http.ResponseWriter, r *http.Request) {
	hostname := r.URL.Query().Get("hostname")

	var pools []zfs.ZFSPool
	var err error

	if hostname != "" {
		pools, err = zfs.GetZFSPoolsByHostname(db.DB, hostname)
	} else {
		pools, err = zfs.GetAllZFSPools(db.DB)
	}

	if err != nil {
		log.Printf("❌ Failed to get ZFS pools: %v", err)
		JSONError(w, "Failed to retrieve ZFS pools", http.StatusInternalServerError)
		return
	}

	if pools == nil {
		pools = []zfs.ZFSPool{}
	}

	// Add device count for each pool (deduplicated by position)
	response := make([]ZFSPoolWithCount, len(pools))
	overdueDays := zfs.ScrubOverdueDays(db.DB)
	for i, pool := range pools {
		response[i].ZFSPool = pool
		// Use CountZFSDisks which deduplicates by vdev_parent:vdev_index
		count, err := zfs.CountZFSDisks(db.DB, pool.ID)
		if err != nil {
			log.Printf("⚠️  Failed to count disks for pool %d: %v", pool.ID, err)
			count = 0
		}
		response[i].DeviceCount = count
		response[i].ScrubOverdueDays = overdueDays

		// Compute days since last scrub
		if !pool.LastScanTime.IsZero() {
			response[i].DaysSinceLastScrub = int(time.Since(pool.LastScanTime).Hours() / 24)
		} else {
			response[i].DaysSinceLastScrub = -1 // never scrubbed
		}
	}

	JSONResponse(w, response)
}

// ZFSPool returns a single ZFS pool with its devices
// GET /api/zfs/pools/{hostname}/{poolname}
func ZFSPool(w http.ResponseWriter, r *http.Request) {
	hostname := r.PathValue("hostname")
	poolName := r.PathValue("poolname")

	if hostname == "" || poolName == "" {
		JSONError(w, "Missing hostname or pool name", http.StatusBadRequest)
		return
	}

	pool, err := zfs.GetZFSPool(db.DB, hostname, poolName)
	if err != nil {
		log.Printf("❌ Failed to get ZFS pool: %v", err)
		JSONError(w, "Failed to retrieve ZFS pool", http.StatusInternalServerError)
		return
	}

	if pool == nil {
		JSONError(w, "Pool not found", http.StatusNotFound)
		return
	}

	devices, err := zfs.GetZFSPoolDevices(db.DB, pool.ID)
	if err != nil {
		log.Printf("⚠️  Failed to get pool devices: %v", err)
		devices = []zfs.ZFSPoolDevice{}
	}

	scrubHistory, err := zfs.GetZFSScrubHistory(db.DB, pool.ID, 5)
	if err != nil {
		log.Printf("⚠️  Failed to get scrub history: %v", err)
		scrubHistory = []zfs.ZFSScrubHistory{}
	}

	datasets, err := zfs.GetDatasetsByPool(db.DB, pool.ID)
	if err != nil {
		log.Printf("⚠️  Failed to get datasets: %v", err)
		datasets = []zfs.ZFSDataset{}
	}

	daysSinceLastScrub := -1
	if !pool.LastScanTime.IsZero() {
		daysSinceLastScrub = int(time.Since(pool.LastScanTime).Hours() / 24)
	}

	response := map[string]interface{}{
		"pool":                   pool,
		"devices":               devices,
		"datasets":              datasets,
		"scrub_history":         scrubHistory,
		"days_since_last_scrub": daysSinceLastScrub,
		"scrub_overdue_days":    zfs.ScrubOverdueDays(db.DB),
	}

	JSONResponse(w, response)
}

// ZFSPoolSummary returns aggregate ZFS stats
// GET /api/zfs/summary
func ZFSPoolSummary(w http.ResponseWriter, r *http.Request) {
	hostname := r.URL.Query().Get("hostname")

	var summary *zfs.ZFSPoolSummary
	var err error

	if hostname != "" {
		summary, err = zfs.GetZFSPoolSummary(db.DB, hostname)
	} else {
		summary, err = zfs.GetGlobalZFSSummary(db.DB)
	}

	if err != nil {
		log.Printf("❌ Failed to get ZFS summary: %v", err)
		JSONError(w, "Failed to retrieve ZFS summary", http.StatusInternalServerError)
		return
	}

	JSONResponse(w, summary)
}

// ─── ZFS Device Endpoints ────────────────────────────────────────────────────

// ZFSPoolDevices returns devices for a specific pool
// GET /api/zfs/pools/{hostname}/{poolname}/devices
func ZFSPoolDevices(w http.ResponseWriter, r *http.Request) {
	hostname := r.PathValue("hostname")
	poolName := r.PathValue("poolname")

	if hostname == "" || poolName == "" {
		JSONError(w, "Missing hostname or pool name", http.StatusBadRequest)
		return
	}

	pool, err := zfs.GetZFSPool(db.DB, hostname, poolName)
	if err != nil {
		log.Printf("❌ Failed to get ZFS pool: %v", err)
		JSONError(w, "Failed to retrieve ZFS pool", http.StatusInternalServerError)
		return
	}

	if pool == nil {
		JSONError(w, "Pool not found", http.StatusNotFound)
		return
	}

	devices, err := zfs.GetZFSPoolDevices(db.DB, pool.ID)
	if err != nil {
		log.Printf("❌ Failed to get pool devices: %v", err)
		JSONError(w, "Failed to retrieve pool devices", http.StatusInternalServerError)
		return
	}

	if devices == nil {
		devices = []zfs.ZFSPoolDevice{}
	}

	JSONResponse(w, devices)
}

// ZFSDeviceBySerial returns a ZFS device by its serial number
// GET /api/zfs/devices/serial/{hostname}/{serial}
func ZFSDeviceBySerial(w http.ResponseWriter, r *http.Request) {
	hostname := r.PathValue("hostname")
	serial := r.PathValue("serial")

	if hostname == "" || serial == "" {
		JSONError(w, "Missing hostname or serial number", http.StatusBadRequest)
		return
	}

	device, err := zfs.GetZFSDeviceBySerial(db.DB, hostname, serial)
	if err != nil {
		log.Printf("❌ Failed to get ZFS device: %v", err)
		JSONError(w, "Failed to retrieve ZFS device", http.StatusInternalServerError)
		return
	}

	if device == nil {
		JSONError(w, "Device not found", http.StatusNotFound)
		return
	}

	pool, _ := zfs.GetZFSPoolByID(db.DB, device.PoolID)

	response := map[string]interface{}{
		"device": device,
		"pool":   pool,
	}

	JSONResponse(w, response)
}

// ─── ZFS Scrub History Endpoints ─────────────────────────────────────────────

// ZFSScrubHistory returns scrub history for a pool
// GET /api/zfs/pools/{hostname}/{poolname}/scrubs
func ZFSScrubHistory(w http.ResponseWriter, r *http.Request) {
	hostname := r.PathValue("hostname")
	poolName := r.PathValue("poolname")

	if hostname == "" || poolName == "" {
		JSONError(w, "Missing hostname or pool name", http.StatusBadRequest)
		return
	}

	limit := 10
	if limitStr := r.URL.Query().Get("limit"); limitStr != "" {
		if l, err := strconv.Atoi(limitStr); err == nil && l > 0 && l <= 100 {
			limit = l
		}
	}

	pool, err := zfs.GetZFSPool(db.DB, hostname, poolName)
	if err != nil {
		log.Printf("❌ Failed to get ZFS pool: %v", err)
		JSONError(w, "Failed to retrieve ZFS pool", http.StatusInternalServerError)
		return
	}

	if pool == nil {
		JSONError(w, "Pool not found", http.StatusNotFound)
		return
	}

	history, err := zfs.GetZFSScrubHistory(db.DB, pool.ID, limit)
	if err != nil {
		log.Printf("❌ Failed to get scrub history: %v", err)
		JSONError(w, "Failed to retrieve scrub history", http.StatusInternalServerError)
		return
	}

	if history == nil {
		history = []zfs.ZFSScrubHistory{}
	}

	JSONResponse(w, history)
}

// ZFSLastScrub returns the most recent scrub for a pool
// GET /api/zfs/pools/{hostname}/{poolname}/scrubs/last
func ZFSLastScrub(w http.ResponseWriter, r *http.Request) {
	hostname := r.PathValue("hostname")
	poolName := r.PathValue("poolname")

	if hostname == "" || poolName == "" {
		JSONError(w, "Missing hostname or pool name", http.StatusBadRequest)
		return
	}

	pool, err := zfs.GetZFSPool(db.DB, hostname, poolName)
	if err != nil {
		log.Printf("❌ Failed to get ZFS pool: %v", err)
		JSONError(w, "Failed to retrieve ZFS pool", http.StatusInternalServerError)
		return
	}

	if pool == nil {
		JSONError(w, "Pool not found", http.StatusNotFound)
		return
	}

	lastScrub, err := zfs.GetLastScrub(db.DB, pool.ID)
	if err != nil {
		log.Printf("❌ Failed to get last scrub: %v", err)
		JSONError(w, "Failed to retrieve last scrub", http.StatusInternalServerError)
		return
	}

	if lastScrub == nil {
		JSONResponse(w, map[string]interface{}{
			"message": "No scrub history available",
		})
		return
	}

	JSONResponse(w, lastScrub)
}

// ─── ZFS Pool Management Endpoints ───────────────────────────────────────────

// DeleteZFSPool removes a ZFS pool from the database
// DELETE /api/zfs/pools/{hostname}/{poolname}
func DeleteZFSPool(w http.ResponseWriter, r *http.Request) {
	hostname := r.PathValue("hostname")
	poolName := r.PathValue("poolname")

	if hostname == "" || poolName == "" {
		JSONError(w, "Missing hostname or pool name", http.StatusBadRequest)
		return
	}

	pool, err := zfs.GetZFSPool(db.DB, hostname, poolName)
	if err != nil {
		log.Printf("❌ Failed to check ZFS pool: %v", err)
		JSONError(w, "Database error", http.StatusInternalServerError)
		return
	}

	if pool == nil {
		JSONError(w, "Pool not found", http.StatusNotFound)
		return
	}

	if err := zfs.DeleteZFSPool(db.DB, hostname, poolName); err != nil {
		log.Printf("❌ Failed to delete ZFS pool: %v", err)
		JSONError(w, "Failed to delete pool", http.StatusInternalServerError)
		return
	}

	log.Printf("🗑️  Deleted ZFS pool: %s/%s", hostname, poolName)
	JSONResponse(w, map[string]string{
		"status":   "deleted",
		"pool":     poolName,
		"hostname": hostname,
	})
}

// ─── ZFS Health Check Endpoint ───────────────────────────────────────────────

// ZFSHealthCheck returns pools that need attention
// GET /api/zfs/health
func ZFSHealthCheck(w http.ResponseWriter, r *http.Request) {
	hostname := r.URL.Query().Get("hostname")

	var pools []zfs.ZFSPool
	var err error

	if hostname != "" {
		pools, err = zfs.GetZFSPoolsByHostname(db.DB, hostname)
	} else {
		pools, err = zfs.GetAllZFSPools(db.DB)
	}

	if err != nil {
		log.Printf("❌ Failed to get ZFS pools: %v", err)
		JSONError(w, "Failed to retrieve ZFS pools", http.StatusInternalServerError)
		return
	}

	var needsAttention []map[string]interface{}
	for _, pool := range pools {
		issues := []string{}

		if pool.Health == "DEGRADED" {
			issues = append(issues, "Pool is degraded")
		} else if pool.Health == "FAULTED" {
			issues = append(issues, "Pool is faulted")
		} else if pool.Health != "ONLINE" {
			issues = append(issues, "Pool status: "+pool.Health)
		}

		if pool.ReadErrors > 0 {
			issues = append(issues, "Read errors detected")
		}
		if pool.WriteErrors > 0 {
			issues = append(issues, "Write errors detected")
		}
		if pool.ChecksumErrors > 0 {
			issues = append(issues, "Checksum errors detected")
		}

		if pool.CapacityPct >= 90 {
			issues = append(issues, "Capacity above 90%")
		} else if pool.CapacityPct >= 80 {
			issues = append(issues, "Capacity above 80%")
		}

		if pool.Fragmentation >= 75 {
			issues = append(issues, "High fragmentation")
		}

		if len(issues) > 0 {
			needsAttention = append(needsAttention, map[string]interface{}{
				"hostname":     pool.Hostname,
				"pool_name":    pool.PoolName,
				"health":       pool.Health,
				"capacity":     pool.CapacityPct,
				"issues":       issues,
				"total_errors": pool.ReadErrors + pool.WriteErrors + pool.ChecksumErrors,
			})
		}
	}

	if needsAttention == nil {
		needsAttention = []map[string]interface{}{}
	}

	response := map[string]interface{}{
		"total_pools":     len(pools),
		"needs_attention": len(needsAttention),
		"pools":           needsAttention,
	}

	JSONResponse(w, response)
}

// ─── ZFS Drive Cross-Reference Endpoint ──────────────────────────────────────

// ZFSDriveInfo returns ZFS info for a drive by serial number
// GET /api/zfs/drive/{hostname}/{serial}
func ZFSDriveInfo(w http.ResponseWriter, r *http.Request) {
	hostname := r.PathValue("hostname")
	serial := r.PathValue("serial")

	if hostname == "" || serial == "" {
		JSONError(w, "Missing hostname or serial number", http.StatusBadRequest)
		return
	}

	device, err := zfs.GetZFSDeviceBySerial(db.DB, hostname, serial)
	if err != nil {
		log.Printf("❌ Failed to get ZFS device: %v", err)
		JSONError(w, "Failed to retrieve ZFS device info", http.StatusInternalServerError)
		return
	}

	if device == nil {
		JSONResponse(w, map[string]interface{}{
			"in_zfs_pool": false,
			"hostname":    hostname,
			"serial":      serial,
		})
		return
	}

	pool, _ := zfs.GetZFSPoolByID(db.DB, device.PoolID)

	response := map[string]interface{}{
		"in_zfs_pool":     true,
		"hostname":        hostname,
		"serial":          serial,
		"pool_name":       device.PoolName,
		"device_name":     device.DeviceName,
		"vdev_type":       device.VdevType,
		"device_state":    device.State,
		"read_errors":     device.ReadErrors,
		"write_errors":    device.WriteErrors,
		"checksum_errors": device.ChecksumErrors,
	}

	if pool != nil {
		response["pool_health"] = pool.Health
		response["pool_status"] = pool.Status
	}

	JSONResponse(w, response)
}

// ─── Report Handler ──────────────────────────────────────────────────────────

// ProcessZFSFromReport extracts and processes ZFS data from an agent report.
// When EventBus is set, pool degradation and device failure events are published.
func ProcessZFSFromReport(hostname string, payload map[string]interface{}) {
	zfsData, ok := payload["zfs"]
	if !ok || zfsData == nil {
		return
	}

	zfsJSON, err := json.Marshal(zfsData)
	if err != nil {
		log.Printf("⚠️  Failed to marshal ZFS data: %v", err)
		return
	}

	if EventBus != nil {
		if err := zfs.ProcessZFSReportWithEvents(db.DB, EventBus, hostname, zfsJSON); err != nil {
			log.Printf("⚠️  Failed to process ZFS report: %v", err)
		}
	} else {
		if err := zfs.ProcessZFSReport(db.DB, hostname, zfsJSON); err != nil {
			log.Printf("⚠️  Failed to process ZFS report: %v", err)
		}
	}
}

// ZFSDatasets returns datasets. With ?hostname=X it filters to that host;
// without the parameter it returns datasets across every host so the UI
// can render a single global table.
// GET /api/zfs/datasets
// GET /api/zfs/datasets?hostname=server1
func ZFSDatasets(w http.ResponseWriter, r *http.Request) {
	hostname := r.URL.Query().Get("hostname")

	var (
		datasets interface{}
		err      error
	)
	if hostname != "" {
		datasets, err = zfs.GetDatasetsByHostname(db.DB, hostname)
	} else {
		datasets, err = zfs.GetAllDatasets(db.DB)
	}
	if err != nil {
		log.Printf("❌ Failed to get datasets: %v", err)
		JSONError(w, "Failed to retrieve datasets", http.StatusInternalServerError)
		return
	}

	JSONResponse(w, datasets)
}

// ZFSAllDevices returns every pool-device across every host.
// GET /api/zfs/devices
func ZFSAllDevices(w http.ResponseWriter, r *http.Request) {
	devices, err := zfs.GetAllZFSPoolDevices(db.DB)
	if err != nil {
		log.Printf("❌ Failed to get all ZFS devices: %v", err)
		JSONError(w, "Failed to retrieve devices", http.StatusInternalServerError)
		return
	}
	JSONResponse(w, devices)
}

// ZFSAllScrubHistory returns the most recent scrub runs across every host.
// GET /api/zfs/scrubs?limit=100
func ZFSAllScrubHistory(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if l := r.URL.Query().Get("limit"); l != "" {
		if n, err := strconv.Atoi(l); err == nil && n > 0 && n <= 1000 {
			limit = n
		}
	}
	records, err := zfs.GetAllScrubHistory(db.DB, limit)
	if err != nil {
		log.Printf("❌ Failed to get scrub history: %v", err)
		JSONError(w, "Failed to retrieve scrub history", http.StatusInternalServerError)
		return
	}
	JSONResponse(w, records)
}

// ─── Route Registration ──────────────────────────────────────────────────────

// RegisterZFSRoutes registers all ZFS API routes
func RegisterZFSRoutes(mux *http.ServeMux, authMiddleware func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("GET /api/zfs/pools", authMiddleware(ZFSPools))
	mux.HandleFunc("GET /api/zfs/pools/{hostname}/{poolname}", authMiddleware(ZFSPool))
	mux.HandleFunc("DELETE /api/zfs/pools/{hostname}/{poolname}", authMiddleware(DeleteZFSPool))

	mux.HandleFunc("GET /api/zfs/pools/{hostname}/{poolname}/devices", authMiddleware(ZFSPoolDevices))
	mux.HandleFunc("GET /api/zfs/devices/serial/{hostname}/{serial}", authMiddleware(ZFSDeviceBySerial))

	mux.HandleFunc("GET /api/zfs/pools/{hostname}/{poolname}/scrubs", authMiddleware(ZFSScrubHistory))
	mux.HandleFunc("GET /api/zfs/pools/{hostname}/{poolname}/scrubs/last", authMiddleware(ZFSLastScrub))

	mux.HandleFunc("GET /api/zfs/datasets", authMiddleware(ZFSDatasets))
	mux.HandleFunc("GET /api/zfs/devices", authMiddleware(ZFSAllDevices))
	mux.HandleFunc("GET /api/zfs/scrubs", authMiddleware(ZFSAllScrubHistory))

	mux.HandleFunc("GET /api/zfs/summary", authMiddleware(ZFSPoolSummary))
	mux.HandleFunc("GET /api/zfs/health", authMiddleware(ZFSHealthCheck))

	mux.HandleFunc("GET /api/zfs/drive/{hostname}/{serial}", authMiddleware(ZFSDriveInfo))
}
