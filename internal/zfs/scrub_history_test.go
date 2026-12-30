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

// report ingests a scan sent by a host in the server's own timezone.
func report(t *testing.T, d *sql.DB, scan ZFSAgentScan) int64 {
	t.Helper()
	return reportFrom(t, d, time.Now(), scan)
}

func reportFrom(t *testing.T, d *sql.DB, stamp time.Time, scan ZFSAgentScan) int64 {
	t.Helper()
	pool := mirror("sda2", "sdb2")
	pool.Scan = &scan
	raw, err := json.Marshal(ZFSAgentReport{Available: true, Timestamp: stamp, Pools: []ZFSAgentPool{pool}})
	if err != nil {
		t.Fatal(err)
	}
	if err := ProcessZFSReportWithEvents(d, events.NewBus(), "Brain", raw); err != nil {
		t.Fatal(err)
	}
	p, err := GetZFSPool(d, "Brain", "Storage")
	if err != nil || p == nil {
		t.Fatal(p, err)
	}
	return p.ID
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
	done := ZFSAgentScan{Function: "scrub", State: "finished", EndTime: wall("2026-12-13 06:23:22"), Duration: 21558, ProgressPct: 100}
	// Agents find "on " inside "Mon ", so a scan started on a Monday has an end.
	onMonday := running
	onMonday.EndTime = running.StartTime
	if h := history(t, d, report(t, d, onMonday)); len(h) != 1 || !h[0].EndTime.IsZero() {
		t.Fatalf("a running scrub has no end: %+v", h)
	}
	report(t, d, running)
	report(t, d, done)
	id := report(t, d, done)

	h := history(t, d, id)
	if len(h) != 1 {
		t.Fatalf("one scrub must be one row, got %d: %+v", len(h), h)
	}
	got := h[0]
	if got.State != "finished" || got.DurationSecs != 21558 || got.DataExamined != 3672368836771 {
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

	report(t, d, ZFSAgentScan{Function: "scrub", State: "scanning", StartTime: wall("2026-09-24 17:00:00")})
	id := report(t, d, ZFSAgentScan{Function: "resilver", EndTime: wall("2026-09-24 17:27:08"), Duration: 1081})

	h := history(t, d, id)
	if len(h) != 2 || h[0].ScanType != "resilver" || h[0].State != "finished" || h[1].State != "scanning" {
		t.Fatalf("unexpected history: %+v", h)
	}
}

// "scrub paused since P / scrub started on S / 0B repaired, 18% done" reaches the
// server as finished, with start = P and end = S.
func TestScrubHistory_PauseKeepsTheRealResult(t *testing.T) {
	loc := inChicago(t)
	d := zfsTestDB(t)

	running := ZFSAgentScan{Function: "scrub", State: "scanning", StartTime: wall("2026-12-13 00:24:03")}
	report(t, d, running)
	id := report(t, d, ZFSAgentScan{Function: "scrub", State: "finished", ProgressPct: 18.46,
		StartTime: wall("2026-12-13 02:00:00"), EndTime: wall("2026-12-13 00:24:03"), Duration: -5757})
	// Agents find "on " inside "Mon ", so a pause on a Monday has start = end.
	report(t, d, ZFSAgentScan{Function: "scrub", State: "finished",
		StartTime: wall("2026-12-14 02:00:00"), EndTime: wall("2026-12-14 02:00:00")})
	if h := history(t, d, id); len(h) != 1 || h[0].State != "scanning" {
		t.Fatalf("a pause must not close the scrub: %+v", h)
	}
	if pool, _ := GetZFSPool(d, "Brain", "Storage"); pool.ScanState != "paused" {
		t.Errorf("pool scan state = %q, want paused", pool.ScanState)
	}
	report(t, d, running)
	report(t, d, ZFSAgentScan{Function: "scrub", State: "finished", EndTime: wall("2026-12-13 09:00:00"), Duration: 30957, ErrorsFound: 2})

	h := history(t, d, id)
	if len(h) != 1 || h[0].DurationSecs != 30957 || h[0].ErrorsFound != 2 ||
		!h[0].EndTime.Equal(time.Date(2026, 12, 13, 9, 0, 0, 0, loc)) {
		t.Fatalf("real result lost: %+v", h)
	}
}

// Each host's times are read in its own timezone, whatever the server's.
func TestScrubHistory_HostInAnotherTimezone(t *testing.T) {
	chicago := inChicago(t)
	done := ZFSAgentScan{Function: "scrub", State: "finished", EndTime: wall("2026-12-13 06:23:22"), Duration: 21559}
	for name, c := range map[string]struct{ server, host *time.Location }{
		"UTC host":              {chicago, time.UTC},
		"UTC server":            {time.UTC, chicago},
		"neither is UTC":        {chicago, time.FixedZone("", 9*3600)},
		"both in the same zone": {chicago, chicago},
	} {
		t.Run(name, func(t *testing.T) {
			time.Local = c.server
			d := zfsTestDB(t)
			stamp := time.Date(2026, 12, 13, 7, 0, 0, 0, c.host)
			id := reportFrom(t, d, stamp, ZFSAgentScan{Function: "none"})
			want := time.Date(2026, 12, 13, 6, 23, 22, 0, c.host)

			// v3.9.4 already stored this scrub, with the host's wall clock.
			if _, err := d.Exec(`INSERT INTO zfs_scrub_history (pool_id, hostname, pool_name, state, start_time, end_time, duration_secs, time_remaining)
				VALUES (?, 'Brain', 'Storage', 'finished', '2026-12-13 06:23:22', '2026-12-13 06:23:22', 21559, 0)`, id); err != nil {
				t.Fatal(err)
			}
			reportFrom(t, d, stamp, done)
			if h := history(t, d, id); len(h) != 1 {
				t.Fatalf("upgrade duplicated the last scrub: %+v", h)
			}

			d.Exec("DELETE FROM zfs_scrub_history")
			// One second off the duration, as zpool rounds.
			reportFrom(t, d, stamp, ZFSAgentScan{Function: "scrub", State: "scanning", StartTime: wall("2026-12-13 00:24:02")})
			reportFrom(t, d, stamp, done)
			reportFrom(t, d, stamp, done)
			h := history(t, d, id)
			if len(h) != 1 || !h[0].EndTime.Equal(want) {
				t.Errorf("history = %+v, want one row ending %v", h, want)
			}
			if p, _ := GetZFSPool(d, "Brain", "Storage"); !p.LastScanTime.Equal(want) {
				t.Errorf("last scan = %v, want %v", p.LastScanTime, want)
			}
		})
	}
}

// A report only carries the host's current offset, so after a clock change the
// same scan reads an hour differently.
func TestScrubHistory_ClockChangeInAnotherTimezone(t *testing.T) {
	inChicago(t) // restores time.Local
	zone := func(name string) *time.Location {
		loc, err := time.LoadLocation(name)
		if err != nil {
			t.Fatal(err)
		}
		return loc
	}
	autumn, winter := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC), time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	finished := ZFSAgentScan{Function: "scrub", State: "finished", EndTime: wall("2026-10-11 06:36:32"), Duration: 22349}

	for name, c := range map[string]struct {
		server, host  string
		before, after time.Time
		scan          ZFSAgentScan
	}{
		"finished":                        {"UTC", "America/Chicago", autumn, winter, finished},
		"finished, zones agree later":     {"UTC", "Europe/London", autumn, winter, finished},
		"finished, only server has DST":   {"America/Chicago", "America/Lima", winter, autumn, finished},
		"running, zones agree later":      {"UTC", "Europe/London", autumn, winter, ZFSAgentScan{Function: "scrub", State: "scanning", StartTime: wall("2026-10-24 22:00:00")}},
		"running, server's repeated hour": {"America/Chicago", "America/New_York", winter, winter, ZFSAgentScan{Function: "scrub", State: "scanning", StartTime: wall("2026-11-01 02:24:03")}},
	} {
		t.Run(name, func(t *testing.T) {
			time.Local = zone(c.server)
			d := zfsTestDB(t)
			var id int64
			for _, at := range []time.Time{c.before, c.after, c.after} {
				id = reportFrom(t, d, at.In(zone(c.host)), c.scan)
			}
			if h := history(t, d, id); len(h) != 1 {
				t.Errorf("want one row, got %+v", h)
			}
		})
	}
}

// The clock changes in the middle of the scrub.
func TestScrubHistory_CompletionAfterAClockChange(t *testing.T) {
	chicago := inChicago(t)
	time.Local = time.UTC
	d := zfsTestDB(t)
	reportFrom(t, d, time.Date(2026, 11, 1, 0, 30, 0, 0, chicago),
		ZFSAgentScan{Function: "scrub", State: "scanning", StartTime: wall("2026-11-01 00:00:01")})
	id := reportFrom(t, d, time.Date(2026, 11, 1, 6, 0, 0, 0, chicago),
		ZFSAgentScan{Function: "scrub", State: "finished", EndTime: wall("2026-11-01 05:02:40"), Duration: 21759})
	if h := history(t, d, id); len(h) != 1 || h[0].State != "finished" {
		t.Errorf("want one finished row, got %+v", h)
	}
}

// v3.9.4 stored the start of a running scrub as the host's wall clock.
func TestScrubHistory_UpgradeDuringAScrub(t *testing.T) {
	chicago := inChicago(t)
	running := ZFSAgentScan{Function: "scrub", State: "scanning", StartTime: wall("2026-12-13 00:24:03")}
	done := ZFSAgentScan{Function: "scrub", State: "finished", EndTime: wall("2026-12-13 06:23:22"), Duration: 21558}
	for name, c := range map[string]struct{ server, host *time.Location }{
		"UTC server":            {time.UTC, chicago},
		"UTC server, host east": {time.UTC, time.FixedZone("", 2*3600)},
		"UTC host":              {chicago, time.UTC},
		"same zone":             {chicago, chicago},
	} {
		for _, reports := range [][]ZFSAgentScan{{running, running, done, done}, {done, done}} {
			t.Run(name, func(t *testing.T) {
				time.Local = c.server
				d := zfsTestDB(t)
				stamp := time.Date(2026, 12, 13, 7, 0, 0, 0, c.host)
				id := reportFrom(t, d, stamp, ZFSAgentScan{Function: "none"})
				if _, err := d.Exec(`INSERT INTO zfs_scrub_history (pool_id, hostname, pool_name, state, start_time, duration_secs, time_remaining)
					VALUES (?, 'Brain', 'Storage', 'scanning', '2026-12-13 00:24:03', 0, 0)`, id); err != nil {
					t.Fatal(err)
				}
				for _, scan := range reports {
					reportFrom(t, d, stamp, scan)
				}
				h := history(t, d, id)
				start := time.Date(2026, 12, 13, 0, 24, 3, 0, c.host)
				if len(h) != 1 || h[0].State != "finished" || h[0].StartTime.Sub(start).Abs() > time.Second {
					t.Errorf("want one finished row from %v, got %+v", start, h)
				}
			})
		}
	}
}

// Hourly scrubs of a small pool are not clock changes.
func TestScrubHistory_HourlyScrubs(t *testing.T) {
	inChicago(t)
	d := zfsTestDB(t)
	first := time.Now().UTC().Truncate(time.Second).Add(-70 * time.Minute)
	var id int64
	for _, end := range []time.Time{first, first.Add(time.Hour)} {
		id = reportFrom(t, d, time.Now().UTC(), ZFSAgentScan{Function: "scrub", State: "finished", EndTime: end, Duration: 2})
	}
	if h := history(t, d, id); len(h) != 2 {
		t.Errorf("want two rows, got %+v", h)
	}
}

// The agent was offline from the middle of one scrub to the end of the next.
func TestScrubHistory_TwoScrubsAreNotFused(t *testing.T) {
	inChicago(t)
	d := zfsTestDB(t)

	report(t, d, ZFSAgentScan{Function: "scrub", State: "scanning", StartTime: wall("2026-11-08 00:24:03")})
	id := report(t, d, ZFSAgentScan{Function: "scrub", State: "finished", EndTime: wall("2026-12-13 06:23:22"), Duration: 21559})

	h := history(t, d, id)
	if len(h) != 2 || h[0].State != "finished" || h[1].State != "scanning" {
		t.Fatalf("want two separate scrubs, got %+v", h)
	}
}

// Agents cannot read "in 1 days 07:59:19", so a long scan has no duration.
func TestScrubHistory_ResilverOverADay(t *testing.T) {
	inChicago(t)
	d := zfsTestDB(t)

	report(t, d, ZFSAgentScan{Function: "resilver", State: "scanning", StartTime: wall("2026-12-01 00:00:00")})
	id := report(t, d, ZFSAgentScan{Function: "resilver", EndTime: wall("2026-12-02 07:59:19")})

	h := history(t, d, id)
	if len(h) != 1 || h[0].State != "finished" || h[0].DurationSecs != 115159 ||
		h[0].EndTime.Sub(h[0].StartTime) != 115159*time.Second {
		t.Fatalf("want one finished resilver of 115159 s, got %+v", h)
	}
}

func TestMergeScrubHistory_LegacyRows(t *testing.T) {
	inChicago(t)
	d := zfsTestDB(t)
	id := report(t, d, ZFSAgentScan{Function: "none"})

	// As v3.9.4 wrote them, from a real install.
	for _, r := range [][]any{
		{"scrub", "finished", "2026-06-12 23:28:26", "2026-06-12 23:28:26", 19630, 0},
		{"scrub", "scanning", "2026-07-01 00:00:00", nil, 0, 100}, // its end was never seen
		{"scrub", "finished", "2026-08-01 06:05:57", "2026-08-01 06:05:57", 21957, 0},
		{"scrub", "scanning", "2026-09-22 09:00:45", nil, 0, 4211129534382},
		{"scrub", "finished", "2026-09-22 15:25:41", "2026-09-22 15:25:41", 23096, 0},
		{"resilver", "scanning", "2026-09-22 16:07:25", nil, 0, 4211129534382},
		{"resilver", "", "2026-09-22 16:30:50", "2026-09-22 16:30:50", 1405, 0},
		{"scrub", "scanning", "2026-10-01 00:00:00", nil, 0, 100}, // cut short by a resilver
		{"resilver", "", "2026-10-01 00:30:00", "2026-10-01 00:30:00", 1200, 0},
		{"scrub", "scanning", "2026-11-08 00:24:02", nil, 0, 100}, // followed by a row in the new format
		{"scrub", "finished", "2026-11-08 00:50:00", "2026-11-08 06:50:00", 21600, 0},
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
		{"scrub", "finished", "2026-11-08 00:50:00", 0},
		{"scrub", "scanning", "2026-11-08 00:24:02", 100},
		{"resilver", "finished", "2026-10-01 00:10:00", 0},
		{"scrub", "scanning", "2026-10-01 00:00:00", 100},
		{"resilver", "finished", "2026-09-22 16:07:25", 4211129534382},
		{"scrub", "finished", "2026-09-22 09:00:45", 4211129534382},
		{"scrub", "finished", "2026-08-01 00:00:00", 0},
		{"scrub", "scanning", "2026-07-01 00:00:00", 100},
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
	// Pool recreated under the same name while its last row was still open.
	d.Exec("UPDATE zfs_scrub_history SET start_time = ? WHERE state = 'scanning'", time.Now().AddDate(0, 0, -20).Format(timeFormat))
	publish(ZFSAgentScan{Function: "none", State: "none"})
	if overdue != 2 {
		t.Errorf("a row that never closed must not mute the alert, got %d", overdue)
	}
}
