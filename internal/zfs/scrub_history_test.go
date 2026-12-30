package zfs

import (
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"vigil/internal/events"
)

// inChicago runs the test with the server in the monitored host's timezone,
// which is what TZ is for.
func inChicago(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Skip("no tzdata")
	}
	prev := time.Local
	time.Local = loc
	t.Cleanup(func() { time.Local = prev })
	return loc
}

// The agent parses `zpool status` without a zone, so a wall-clock time arrives
// labelled as UTC.
func wall(s string) time.Time {
	t, err := time.Parse(timeFormat, s)
	if err != nil {
		panic(err)
	}
	return t
}

func report(t *testing.T, d *sql.DB, scan ZFSAgentScan) int64 {
	t.Helper()
	pool := mirror("sda2", "sdb2")
	pool.Scan = &scan
	id, err := processPool(d, "Brain", pool)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func history(t *testing.T, d *sql.DB, poolID int64) []ZFSScrubHistory {
	t.Helper()
	h, err := GetZFSScrubHistory(d, poolID, 100)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestScrubHistory_CompletionClosesTheRunningRow(t *testing.T) {
	loc := inChicago(t)
	d := zfsTestDB(t)

	running := ZFSAgentScan{Function: "scrub", State: "scanning", StartTime: wall("2026-12-13 00:24:03"), DataExamined: 3672368836771}
	done := ZFSAgentScan{Function: "scrub", State: "finished", EndTime: wall("2026-12-13 06:23:22"), Duration: 21559, ProgressPct: 100}
	report(t, d, running)
	report(t, d, running)
	report(t, d, done)
	id := report(t, d, done)

	h := history(t, d, id)
	if len(h) != 1 {
		t.Fatalf("one scrub must be one row, got %d: %+v", len(h), h)
	}
	got := h[0]
	if got.State != "finished" || got.DurationSecs != 21559 || got.DataExamined != 3672368836771 {
		t.Errorf("row not completed: %+v", got)
	}
	if want := time.Date(2026, 12, 13, 0, 24, 3, 0, loc); !got.StartTime.Equal(want) {
		t.Errorf("start = %v, want %v", got.StartTime, want)
	}
	if want := time.Date(2026, 12, 13, 6, 23, 22, 0, loc); !got.EndTime.Equal(want) {
		t.Errorf("end = %v, want %v", got.EndTime, want)
	}
	pool, err := GetZFSPool(d, "Brain", "Storage")
	if err != nil || !pool.LastScanTime.Equal(got.EndTime) {
		t.Errorf("last scan = %v (%v), want %v", pool.LastScanTime, err, got.EndTime)
	}
}

// Seen only once it had finished: the start comes from end - duration. The next
// scrub, across a DST change, must still be a single new row.
func TestScrubHistory_MissedStartAndDST(t *testing.T) {
	loc := inChicago(t)
	d := zfsTestDB(t)

	report(t, d, ZFSAgentScan{Function: "scrub", State: "finished", EndTime: wall("2026-10-11 06:36:32"), Duration: 22349})
	report(t, d, ZFSAgentScan{Function: "scrub", State: "scanning", StartTime: wall("2026-11-01 00:00:01")})
	done := ZFSAgentScan{Function: "scrub", State: "finished", EndTime: wall("2026-11-01 05:02:40"), Duration: 21759}
	report(t, d, done)
	id := report(t, d, done)

	h := history(t, d, id)
	if len(h) != 2 {
		t.Fatalf("want 2 rows, got %d: %+v", len(h), h)
	}
	if want := time.Date(2026, 11, 1, 0, 0, 1, 0, loc); !h[0].StartTime.Equal(want) {
		t.Errorf("DST scrub start = %v, want %v", h[0].StartTime, want)
	}
	if want := time.Date(2026, 10, 11, 0, 24, 3, 0, loc); !h[1].StartTime.Equal(want) {
		t.Errorf("derived start = %v, want %v", h[1].StartTime, want)
	}
}

// Agents send no state for "resilvered X in HH:MM:SS with 0 errors on DATE".
func TestScrubHistory_ResilverIsNotMergedIntoAScrub(t *testing.T) {
	inChicago(t)
	d := zfsTestDB(t)

	report(t, d, ZFSAgentScan{Function: "scrub", State: "scanning", StartTime: wall("2026-09-24 10:00:00")})
	report(t, d, ZFSAgentScan{Function: "resilver", State: "scanning", StartTime: wall("2026-09-24 17:09:07")})
	id := report(t, d, ZFSAgentScan{Function: "resilver", EndTime: wall("2026-09-24 17:27:08"), Duration: 1081})

	h := history(t, d, id)
	if len(h) != 2 || h[0].ScanType != "resilver" || h[0].State != "finished" || h[1].State != "scanning" {
		t.Fatalf("unexpected history: %+v", h)
	}
}

func TestMergeScrubHistory_LegacyRows(t *testing.T) {
	inChicago(t)
	d := zfsTestDB(t)
	id := report(t, d, ZFSAgentScan{Function: "none"})

	// As v3.9.4 wrote them, from a real install.
	for _, r := range [][]any{
		{"scrub", "finished", "2026-06-12 23:28:26", "2026-06-12 23:28:26", 19630, 0},
		{"scrub", "scanning", "2026-09-22 09:00:45", nil, 0, 4211129534382},
		{"scrub", "finished", "2026-09-22 15:25:41", "2026-09-22 15:25:41", 23096, 0},
		{"resilver", "scanning", "2026-09-22 16:07:25", nil, 0, 4211129534382},
		{"resilver", "", "2026-09-22 16:30:50", "2026-09-22 16:30:50", 1405, 0},
		{"scrub", "scanning", "2026-12-13 00:24:03", nil, 0, 3672368836771},
	} {
		if _, err := d.Exec(`INSERT INTO zfs_scrub_history
			(pool_id, hostname, pool_name, scan_type, state, start_time, end_time, duration_secs, data_examined, time_remaining)
			VALUES (?, 'Brain', 'Storage', ?, ?, ?, ?, ?, ?, 0)`, append([]any{id}, r...)...); err != nil {
			t.Fatal(err)
		}
	}

	for i := 0; i < 2; i++ { // runs at every start
		if err := MergeScrubHistory(d); err != nil {
			t.Fatal(err)
		}
	}

	h := history(t, d, id)
	want := []struct {
		scanType, state, start string
		examined               int64
	}{
		{"scrub", "scanning", "2026-12-13 00:24:03", 3672368836771}, // still running: untouched
		{"resilver", "finished", "2026-09-22 16:07:25", 4211129534382},
		{"scrub", "finished", "2026-09-22 09:00:45", 4211129534382},
		{"scrub", "finished", "2026-06-12 18:01:16", 0},
	}
	if len(h) != len(want) {
		t.Fatalf("want %d rows, got %d: %+v", len(want), len(h), h)
	}
	for i, w := range want {
		g := h[i]
		if g.ScanType != w.scanType || g.State != w.state || g.DataExamined != w.examined ||
			g.StartTime.In(time.Local).Format(timeFormat) != w.start {
			t.Errorf("row %d = %+v, want %+v", i, g, w)
		}
	}
}

func TestScrubOverdue_NotWhileScrubbing(t *testing.T) {
	d := zfsTestDB(t)
	bus := events.NewBus()
	var overdue int
	bus.Subscribe(func(e events.Event) {
		if e.Type == events.ZFSScrubOverdue {
			overdue++
		}
	})

	publish := func(scan ZFSAgentScan) {
		pool := mirror("sda2", "sdb2")
		pool.Scan = &scan
		raw, _ := json.Marshal(ZFSAgentReport{Available: true, Pools: []ZFSAgentPool{pool}})
		if err := ProcessZFSReportWithEvents(d, bus, "Brain", raw); err != nil {
			t.Fatal(err)
		}
	}

	publish(ZFSAgentScan{Function: "scrub", State: "finished", EndTime: time.Now().AddDate(0, 0, -20).UTC(), Duration: 60})
	if overdue != 1 {
		t.Fatalf("20 days without a scrub must alert once, got %d", overdue)
	}
	publish(ZFSAgentScan{Function: "scrub", State: "scanning", StartTime: time.Now().Add(-time.Hour).UTC()})
	if overdue != 1 {
		t.Errorf("a running scrub must not be reported as overdue")
	}
}
