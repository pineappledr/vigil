package zfs

import (
	"database/sql"
	"time"
)

const timeFormat = "2006-01-02 15:04:05"

// parseNullTime parses a nullable timestamp read from SQLite, tolerating both the
// bare `2006-01-02 15:04:05` layout and RFC3339 (`2006-01-02T15:04:05Z`). Parsing
// with only the bare layout silently failed on RFC3339 values and left the zero
// value (the `0001-01-01T00:00:00Z` bug, same class fixed for agents in #36).
//
// Columns hold server-local wall-clock time without a zone (see nowString), and
// the driver returns them labelled "Z", hence wallClock.
func parseNullTime(ns sql.NullString) time.Time {
	if !ns.Valid || ns.String == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339, timeFormat, "2006-01-02 15:04:05.999999999-07:00"} {
		if t, err := time.Parse(layout, ns.String); err == nil {
			return wallClock(t).UTC()
		}
	}
	return time.Time{}
}

// wallClock re-reads a zone-less time that was labelled UTC as server-local time.
// Agents parse `zpool status` that way too, so the server's TZ must match the
// host's. A time with a real offset is left alone.
func wallClock(t time.Time) time.Time {
	if _, offset := t.Zone(); offset != 0 || t.IsZero() {
		return t
	}
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.Local)
}

func nullTimeString(t time.Time) interface{} {
	if t.IsZero() {
		return nil
	}
	return t.Local().Format(timeFormat)
}

func nowString() string {
	return time.Now().Format(timeFormat)
}

func getID(db *sql.DB, query string, args ...interface{}) (int64, error) {
	var id int64
	err := db.QueryRow(query, args...).Scan(&id)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return id, err
}

func existsQuery(db *sql.DB, query string, args ...interface{}) (bool, error) {
	var exists int
	err := db.QueryRow(query, args...).Scan(&exists)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return exists > 0, nil
}
