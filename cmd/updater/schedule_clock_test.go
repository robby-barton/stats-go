package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/jonboulle/clockwork"
	"go.uber.org/zap"

	"github.com/robby-barton/stats-go/internal/espn"
	"github.com/robby-barton/stats-go/internal/updater"
)

// ---------------------------------------------------------------------------
// Fake-clock schedule timing tests
//
// These tests register the real scheduledSports entries on a gocron scheduler
// pinned to a frozen fake clock and a deliberately non-Eastern location, then
// assert the scheduler's actual computed next run times. The women's crons
// must hold their Eastern wall-clock semantics (CRON_TZ=America/New_York)
// regardless of the process location — including the two-minute offset from
// the men's */5 games grid and across DST — while the football and men's
// basketball crons keep their process-local semantics.
// ---------------------------------------------------------------------------

// registerScheduleAt registers one sport's schedule jobs on a scheduler using
// loc as the process location and a fake clock frozen at now. The frozen
// clock means no job ever fires; only the computed schedule is observable.
func registerScheduleAt(
	t *testing.T,
	ss sportSchedule,
	sport espn.Sport,
	loc *time.Location,
	now time.Time,
) []gocron.Job {
	t.Helper()

	log := zap.NewNop().Sugar()
	s, err := gocron.NewScheduler(gocron.WithLocation(loc), gocron.WithClock(clockwork.NewFakeClockAt(now)))
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	u, err := updater.NewUpdater(testDB(t), log, espn.NewClientForSport(sport))
	if err != nil {
		t.Fatalf("NewUpdater: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	al := newAlerter(log)
	d := newDeployer(log, "", al)
	var wg sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		if err := s.Shutdown(); err != nil {
			t.Error(err)
		}
		wg.Wait()
		d.stop()
	})

	ss.registerJobs(ctx, s, log, u, d, al, &wg, false, false)
	s.Start()
	return s.Jobs()
}

// nextRunMatrix maps each registered job to its first two computed run
// times, as a set keyed by the RFC 3339 instants so the tests never depend
// on the scheduler's map iteration order.
func nextRunMatrix(t *testing.T, jobs []gocron.Job) map[string][]time.Time {
	t.Helper()
	if len(jobs) != 3 {
		t.Fatalf("registered %d jobs, want 3 (games, team info, season init)", len(jobs))
	}
	out := map[string][]time.Time{}
	for _, j := range jobs {
		runs, err := j.NextRuns(2)
		if err != nil {
			t.Fatalf("NextRuns: %v", err)
		}
		if len(runs) != 2 {
			t.Fatalf("job has %d computed runs, want 2", len(runs))
		}
		out[j.ID().String()] = runs
	}
	return out
}

// assertRunSet checks that the multiset of first runs equals the wanted
// instants exactly (each job matched once), returning the matched pairs for
// per-job follow-up assertions.
func assertRunSet(t *testing.T, jobs []gocron.Job, want ...time.Time) map[string]time.Time {
	t.Helper()
	got := map[string]time.Time{}
	for _, j := range jobs {
		runs, err := j.NextRuns(1)
		if err != nil {
			t.Fatalf("NextRuns: %v", err)
		}
		got[j.ID().String()] = runs[0]
	}
	remaining := map[string]time.Time{}
	for id, run := range got {
		remaining[id] = run
	}
	for _, w := range want {
		matched := ""
		for id, run := range remaining {
			if run.Equal(w) {
				matched = id
				break
			}
		}
		if matched == "" {
			t.Fatalf("no job next run matches %s; actual runs: %v",
				w.Format(time.RFC3339), got)
		}
		delete(remaining, matched)
	}
	return got
}

// mustZone loads a timezone or fails the test.
func mustZone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("load %s: %v", name, err)
	}
	return loc
}

// TestScheduleNextRuns_WomensTwoMinuteOffset verifies the women's games poll
// fires on the Eastern :02/:07 five-minute grid — two minutes after the
// men's and football */5 polls — while the men's and football crons keep
// firing on the scheduler's own wall clock (process-local, no CRON_TZ).
func TestScheduleNextRuns_WomensTwoMinuteOffset(t *testing.T) {
	chi := mustZone(t, "America/Chicago")
	// Monday 2027-01-11 09:03:27 Central: in-season for all three sports,
	// and just before any grid minute so every next run is unambiguous.
	now := time.Date(2027, 1, 11, 9, 3, 27, 0, chi)

	sports := scheduledSports(true)

	// Women's: Eastern 10:07 EST = Central 09:07 — off the men's grid.
	ncaaw := assertRunSet(t,
		registerScheduleAt(t, sports[2].schedule, sports[2].sport, chi, now),
		time.Date(2027, 1, 11, 9, 7, 0, 0, chi), // games poll: ET 10:07
		time.Date(2027, 1, 17, 5, 0, 0, 0, chi), // team info: Sun Jan 17 06:00 ET
		time.Date(2027, 11, 1, 6, 0, 0, 0, chi), // season init: Nov 1 07:00 ET
	)
	for _, run := range ncaaw {
		// The games poll is the only run on the Jan 11 5-minute grid; its
		// minute must be ≡2 (mod 5), never the men's ≡0 grid.
		if run.Day() == 11 && run.Month() == time.January && run.Minute()%5 == 0 {
			t.Errorf("women's run %s lands on the men's */5 grid minute, want the :02 offset", run)
		}
	}

	// Men's: process-local Central 09:05 — on the shared */5 grid.
	assertRunSet(t,
		registerScheduleAt(t, sports[1].schedule, sports[1].sport, chi, now),
		time.Date(2027, 1, 11, 9, 5, 0, 0, chi), // games poll
		time.Date(2027, 1, 17, 5, 0, 0, 0, chi), // team info: Sunday 05:00 local
		time.Date(2027, 11, 1, 6, 0, 0, 0, chi), // season init: Nov 1 06:00 local
	)

	// Football: also process-local Central.
	assertRunSet(t,
		registerScheduleAt(t, sports[0].schedule, sports[0].sport, chi, now),
		time.Date(2027, 1, 11, 9, 5, 0, 0, chi), // games poll
		time.Date(2027, 1, 17, 5, 0, 0, 0, chi), // team info: Sunday 05:00 local
		time.Date(2027, 8, 10, 6, 0, 0, 0, chi), // season init: Aug 10 06:00 local
	)
}

// TestScheduleNextRuns_WomensSeasonWindowIsEasternCutoff verifies the
// women's season window (months 1-4, 11-12) is evaluated in Eastern time:
// late on October 31 Eastern the next women's poll is the November 1 00:02
// Eastern tick, which is still October 31 on the Central scheduler clock.
// The process-local men's and football crons do not fire until November 1
// local.
func TestScheduleNextRuns_WomensSeasonWindowIsEasternCutoff(t *testing.T) {
	chi := mustZone(t, "America/Chicago")
	// Saturday 2026-10-31 22:30 Central = 23:30 Eastern (still October in
	// both zones; the women's poll is out of season until midnight ET).
	now := time.Date(2026, 10, 31, 22, 30, 0, 0, chi)

	sports := scheduledSports(true)

	// Women's: Nov 1 00:02 Eastern (EDT, UTC-4) = Oct 31 23:02 Central —
	// the Eastern month boundary opens the season an hour before midnight
	// on the scheduler's own clock.
	assertRunSet(t,
		registerScheduleAt(t, sports[2].schedule, sports[2].sport, chi, now),
		time.Date(2026, 10, 31, 23, 2, 0, 0, chi), // games poll: Nov 1 00:02 ET
		time.Date(2026, 11, 1, 5, 0, 0, 0, chi),   // team info: Sun Nov 1 06:00 ET
		time.Date(2026, 11, 1, 6, 0, 0, 0, chi),   // season init: Nov 1 07:00 ET
	)

	// Football is mid-season in October (months 1, 8–12): its next run is
	// the process-local Central 5-minute grid 22:35, not pulled to Eastern.
	assertRunSet(t,
		registerScheduleAt(t, sports[0].schedule, sports[0].sport, chi, now),
		time.Date(2026, 10, 31, 22, 35, 0, 0, chi), // games poll (in season)
		time.Date(2026, 11, 1, 5, 0, 0, 0, chi),    // team info: Sunday 05:00 local
	)

	// Men's basketball is out of season in October (months 1–4, 11–12): its
	// month window is process-local, so the next tick is November 1 on the
	// scheduler clock — not the Eastern November boundary at 23:05 local.
	assertRunSet(t,
		registerScheduleAt(t, sports[1].schedule, sports[1].sport, chi, now),
		time.Date(2026, 11, 1, 0, 0, 0, 0, chi), // games poll: Nov 1 00:00 local (still CDT)
		time.Date(2026, 11, 1, 5, 0, 0, 0, chi), // team info: Sunday 05:00 local
	)
}

// TestScheduleNextRuns_WomensDSTFallBack verifies the Eastern-pinned season
// initialization fires at 07:00 Eastern wall clock on the fall-back morning
// (2026-11-01, when 02:00 EDT becomes 01:00 EST): 06:00 Central, one hour
// earlier than a scheduler-local 07:00 reading would place it.
func TestScheduleNextRuns_WomensDSTFallBack(t *testing.T) {
	chi := mustZone(t, "America/Chicago")
	// Saturday evening before the fall-back transition.
	now := time.Date(2026, 10, 31, 19, 30, 0, 0, chi)

	sports := scheduledSports(true)
	jobs := registerScheduleAt(t, sports[2].schedule, sports[2].sport, chi, now)
	runsByJob := nextRunMatrix(t, jobs)

	// The season-init job is the one whose first run is on November 1.
	var second time.Time
	found := false
	for _, runs := range runsByJob {
		if runs[0].Day() == 1 && runs[0].Month() == time.November && runs[0].Hour() == 6 {
			second = runs[1]
			found = true
		}
	}
	if !found {
		t.Fatalf("no season-init run at Nov 1 06:00 Central (07:00 EST) among %v", runsByJob)
	}
	// The retry cadence is daily at the same Eastern wall clock, which
	// stays 06:00 Central now that both zones are on standard time.
	want := time.Date(2026, 11, 2, 6, 0, 0, 0, chi)
	if !second.Equal(want) {
		t.Errorf("second season-init run = %s, want %s (daily 07:00 Eastern)", second, want)
	}
}

// TestScheduleNextRuns_WomensDSTSpringForward verifies the women's games
// poll keeps the Eastern 5-minute :02 grid across the spring-forward night
// (2027-03-14): the 02:0x–02:59 Eastern wall-clock minutes do not exist, so
// after 01:57 EST the next run is 03:02 EDT — one absolute hour later.
func TestScheduleNextRuns_WomensDSTSpringForward(t *testing.T) {
	// America/Phoenix has no DST, so every wall-clock difference below is
	// attributable to Eastern's transition, not the scheduler's.
	phx := mustZone(t, "America/Phoenix")
	// 2027-03-14 01:01 Eastern (EST) = 2027-03-13 23:01 Phoenix.
	now := time.Date(2027, 3, 14, 1, 1, 0, 0, mustZone(t, "America/New_York")).
		In(phx)

	sports := scheduledSports(true)
	jobs := registerScheduleAt(t, sports[2].schedule, sports[2].sport, phx, now)

	for _, j := range jobs {
		runs, err := j.NextRuns(13)
		if err != nil {
			t.Fatalf("NextRuns: %v", err)
		}
		// Only the games poll runs this often; skip the others.
		if len(runs) < 13 || runs[0].Minute()%5 != 2 {
			continue
		}
		for i, run := range runs {
			minute := 2 + 5*(i%12)
			phxWant := time.Date(2027, 3, 13, 23, minute, 0, 0, phx)
			if i == 12 {
				// 03:02 EDT (UTC-4) = 00:02 Phoenix — the Eastern 02:00
				// hour was skipped entirely.
				phxWant = time.Date(2027, 3, 14, 0, 2, 0, 0, phx)
			}
			if !run.Equal(phxWant) {
				t.Fatalf("run %d = %s, want %s (Eastern 5-minute grid across spring forward)",
					i, run, phxWant)
			}
			if et := run.In(mustZone(t, "America/New_York")); et.Minute()%5 != 2 {
				t.Fatalf("run %d = %s Eastern, want minute ≡2 (mod 5)", i, et)
			}
		}
		return
	}
	t.Fatalf("no games-poll job found with 13 computed runs among %d jobs", len(jobs))
}
