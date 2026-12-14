package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/go-co-op/gocron/v2"
	"go.uber.org/zap"

	"github.com/robby-barton/stats-go/internal/espn"
	"github.com/robby-barton/stats-go/internal/updater"
)

func TestScheduleCommand_NoNCAAWPollingFlag(t *testing.T) {
	cmd, err := scheduleCommand(zap.NewNop().Sugar(), testDB(t), "")
	if err != nil {
		t.Fatalf("scheduleCommand: %v", err)
	}
	if cmd.Flags().Lookup("ncaaw-polling") != nil {
		t.Fatal("schedule still exposes the ncaaw-polling flag")
	}
}

func TestScheduledSports(t *testing.T) {
	want := []scheduledSport{
		{
			schedule: sportSchedule{
				Name:          "ncaaf",
				GamesCron:     "*/5 * * 1,8-12 *",
				TeamInfoCron:  "0 5 * 1,8-12 0",
				NewSeasonCron: "0 6 10 8 *",
			},
			sport: espn.CollegeFootball,
		},
		{
			schedule: sportSchedule{
				Name:          "ncaam",
				GamesCron:     "*/5 * * 1-4,11-12 *",
				TeamInfoCron:  "0 5 * 1-4,11-12 0",
				NewSeasonCron: "0 6 1 11 *",
			},
			sport: espn.CollegeBasketball,
		},
		{
			schedule: sportSchedule{
				Name:          "ncaaw",
				GamesCron:     "CRON_TZ=America/New_York 2-59/5 * * 1-4,11-12 *",
				TeamInfoCron:  "CRON_TZ=America/New_York 0 6 * 1-4,11-12 0",
				NewSeasonCron: "CRON_TZ=America/New_York 0 7 1-14 11 *",
			},
			sport: espn.CollegeWomensBasketball,
		},
	}
	got := scheduledSports()
	if len(got) != len(want) {
		t.Fatalf("schedule has %d sports, want %d", len(got), len(want))
	}
	for i, sp := range want {
		if got[i] != sp {
			t.Errorf("schedule entry %d = %+v, want %+v", i, got[i], sp)
		}
	}
}

func TestRegisterNCAAWSchedule(t *testing.T) {
	log := zap.NewNop().Sugar()
	u, err := updater.NewUpdater(testDB(t), log, espn.NewClientForSport(espn.CollegeWomensBasketball))
	if err != nil {
		t.Fatalf("NewUpdater: %v", err)
	}
	s, err := gocron.NewScheduler(gocron.WithLocation(time.UTC))
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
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
	ncaaw := scheduledSports()[2]
	ncaaw.schedule.registerJobs(ctx, s, log, u, d, al, &wg, false)
	if len(s.Jobs()) != 3 {
		t.Fatalf("women's schedule jobs = %d, want 3 (games, team info, season init with retry)", len(s.Jobs()))
	}
}
