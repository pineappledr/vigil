package zfs

import (
	"database/sql"
	"fmt"
	"log"
	"time"
)

// ─── Scrub History Operations ────────────────────────────────────────────────

// InsertZFSScrubHistory adds a new scrub/resilver history record
func InsertZFSScrubHistory(db *sql.DB, record *ZFSScrubHistory) (int64, error) {
	// CRITICAL: Validate start_time - use current time if not set (NOT NULL constraint)
	startTime := record.StartTime
	if startTime.IsZero() {
		startTime = time.Now()
	}

	result, err := db.Exec(`
		INSERT INTO zfs_scrub_history (
			pool_id, hostname, pool_name, scan_type, state,
			start_time, end_time, duration_secs,
			data_examined, data_total, errors_found,
			bytes_repaired, blocks_repaired,
			progress_pct, rate_bytes_sec, time_remaining,
			created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		record.PoolID, record.Hostname, record.PoolName, record.ScanType, record.State,
		nullTimeString(startTime), nullTimeString(record.EndTime), record.DurationSecs,
		record.DataExamined, record.DataTotal, record.ErrorsFound,
		record.BytesRepaired, record.BlocksRepaired,
		record.ProgressPct, record.RateBytesPerSec, record.TimeRemaining,
		nowString(),
	)

	if err != nil {
		return 0, fmt.Errorf("insert scrub history: %w", err)
	}

	return result.LastInsertId()
}

// completeScrubHistory closes a running row, keeping its start time and the
// amount examined, which `zpool status` no longer reports once the scan ends.
func completeScrubHistory(db *sql.DB, id int64, start time.Time, scan *ZFSAgentScan) error {
	_, err := db.Exec(`
		UPDATE zfs_scrub_history
		SET state = ?, start_time = ?, end_time = ?, duration_secs = ?, errors_found = ?,
			bytes_repaired = ?, progress_pct = ?, time_remaining = 0
		WHERE id = ?
	`, scan.State, nullTimeString(start), nullTimeString(scan.EndTime), scan.Duration, scan.ErrorsFound,
		scan.BytesRepaired, scan.ProgressPct, id)
	return err
}

// MergeScrubHistory repairs rows written up to v3.9.4, which stored each scan
// twice: a "scanning" row that never ended, and a finished one whose start_time
// was its end_time. That equality marks the old rows, so running it again is a no-op.
func MergeScrubHistory(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`
		UPDATE zfs_scrub_history SET state = 'finished'
		WHERE scan_type = 'resilver' AND state = '' AND end_time IS NOT NULL`); err != nil {
		return fmt.Errorf("fix resilver states: %w", err)
	}

	// The finished row is always the next one of the same pool.
	rows, err := tx.Query(`
		SELECT s.id, f.id
		FROM zfs_scrub_history s
		JOIN zfs_scrub_history f ON f.id = (
			SELECT MIN(id) FROM zfs_scrub_history WHERE pool_id = s.pool_id AND id > s.id)
		WHERE s.state IN ('scanning', 'in_progress')
			AND f.state NOT IN ('scanning', 'in_progress')
			AND f.scan_type = s.scan_type
			AND f.start_time = f.end_time
			AND (f.duration_secs = 0 OR ABS(strftime('%s', f.end_time) - f.duration_secs
				- strftime('%s', s.start_time)) <= ?)
	`, int64(scanStartSlack.Seconds()))
	if err != nil {
		return fmt.Errorf("query split scrub rows: %w", err)
	}
	var pairs [][2]int64
	for rows.Next() {
		var p [2]int64
		if err := rows.Scan(&p[0], &p[1]); err != nil {
			rows.Close()
			return err
		}
		pairs = append(pairs, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, p := range pairs {
		if _, err := tx.Exec(`
			UPDATE zfs_scrub_history
			SET (state, end_time, duration_secs, errors_found, bytes_repaired, progress_pct, time_remaining) = (
				SELECT state, end_time, duration_secs, errors_found, bytes_repaired, progress_pct, 0
				FROM zfs_scrub_history WHERE id = ?)
			WHERE id = ?`, p[1], p[0]); err != nil {
			return fmt.Errorf("merge scrub row %d: %w", p[1], err)
		}
		if _, err := tx.Exec("DELETE FROM zfs_scrub_history WHERE id = ?", p[1]); err != nil {
			return err
		}
	}

	// Scans whose start was never seen.
	if _, err := tx.Exec(`
		UPDATE zfs_scrub_history
		SET start_time = datetime(end_time, '-' || duration_secs || ' seconds')
		WHERE start_time = end_time AND duration_secs > 0`); err != nil {
		return fmt.Errorf("fix scrub start times: %w", err)
	}

	if len(pairs) > 0 {
		log.Printf("🧹 Merged %d split scrub history row(s)", len(pairs))
	}
	return tx.Commit()
}

// GetZFSScrubHistory retrieves scrub history for a pool
func GetZFSScrubHistory(db *sql.DB, poolID int64, limit int) ([]ZFSScrubHistory, error) {
	if limit <= 0 {
		limit = 10
	}

	rows, err := db.Query(`
		SELECT id, pool_id, hostname, pool_name, scan_type, state,
			start_time, end_time, duration_secs,
			data_examined, data_total, errors_found,
			bytes_repaired, blocks_repaired,
			progress_pct, rate_bytes_sec, time_remaining,
			created_at
		FROM zfs_scrub_history
		WHERE pool_id = ?
		ORDER BY start_time DESC
		LIMIT ?
	`, poolID, limit)
	if err != nil {
		return nil, fmt.Errorf("query scrub history: %w", err)
	}
	defer rows.Close()

	return scanScrubHistory(rows)
}

// GetLastScrub retrieves the most recent scrub for a pool
func GetLastScrub(db *sql.DB, poolID int64) (*ZFSScrubHistory, error) {
	history, err := GetZFSScrubHistory(db, poolID, 1)
	if err != nil {
		return nil, err
	}
	if len(history) == 0 {
		return nil, nil
	}
	return &history[0], nil
}

// GetScrubHistoryByHostname retrieves scrub history for all pools on a host
func GetScrubHistoryByHostname(db *sql.DB, hostname string, limit int) ([]ZFSScrubHistory, error) {
	if limit <= 0 {
		limit = 50
	}

	rows, err := db.Query(`
		SELECT id, pool_id, hostname, pool_name, scan_type, state,
			start_time, end_time, duration_secs,
			data_examined, data_total, errors_found,
			bytes_repaired, blocks_repaired,
			progress_pct, rate_bytes_sec, time_remaining,
			created_at
		FROM zfs_scrub_history
		WHERE hostname = ?
		ORDER BY start_time DESC
		LIMIT ?
	`, hostname, limit)
	if err != nil {
		return nil, fmt.Errorf("query scrub history by hostname: %w", err)
	}
	defer rows.Close()

	return scanScrubHistory(rows)
}

// GetAllScrubHistory retrieves the most recent scrub records across every host.
func GetAllScrubHistory(db *sql.DB, limit int) ([]ZFSScrubHistory, error) {
	if limit <= 0 {
		limit = 100
	}

	rows, err := db.Query(`
		SELECT id, pool_id, hostname, pool_name, scan_type, state,
			start_time, end_time, duration_secs,
			data_examined, data_total, errors_found,
			bytes_repaired, blocks_repaired,
			progress_pct, rate_bytes_sec, time_remaining,
			created_at
		FROM zfs_scrub_history
		ORDER BY start_time DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("query all scrub history: %w", err)
	}
	defer rows.Close()

	return scanScrubHistory(rows)
}

// ScrubRecordExists checks if a scrub record already exists
func ScrubRecordExists(db *sql.DB, poolID int64, startTime time.Time) (bool, error) {
	if startTime.IsZero() {
		return false, nil
	}

	return existsQuery(db,
		"SELECT 1 FROM zfs_scrub_history WHERE pool_id = ? AND start_time = ?",
		poolID, nullTimeString(startTime),
	)
}

// DeleteOldScrubHistory removes scrub records older than retention period
func DeleteOldScrubHistory(db *sql.DB, retentionDays int) (int64, error) {
	cutoff := time.Now().AddDate(0, 0, -retentionDays)
	result, err := db.Exec(
		"DELETE FROM zfs_scrub_history WHERE start_time < ?",
		cutoff.Format(timeFormat),
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// ─── Helper Functions ────────────────────────────────────────────────────────

func scanScrubHistory(rows *sql.Rows) ([]ZFSScrubHistory, error) {
	var history []ZFSScrubHistory

	for rows.Next() {
		var rec ZFSScrubHistory
		var startTime, endTime, createdAt sql.NullString

		err := rows.Scan(
			&rec.ID, &rec.PoolID, &rec.Hostname, &rec.PoolName, &rec.ScanType, &rec.State,
			&startTime, &endTime, &rec.DurationSecs,
			&rec.DataExamined, &rec.DataTotal, &rec.ErrorsFound,
			&rec.BytesRepaired, &rec.BlocksRepaired,
			&rec.ProgressPct, &rec.RateBytesPerSec, &rec.TimeRemaining,
			&createdAt,
		)
		if err != nil {
			return nil, fmt.Errorf("scan scrub history row: %w", err)
		}

		rec.StartTime = parseNullTime(startTime)
		rec.EndTime = parseNullTime(endTime)
		rec.CreatedAt = parseNullTime(createdAt)

		history = append(history, rec)
	}

	return history, nil
}
