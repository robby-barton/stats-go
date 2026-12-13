package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/jonboulle/clockwork"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/espn"
	"github.com/robby-barton/stats-go/internal/sport"
	"github.com/robby-barton/stats-go/internal/updater"
)

// ---------------------------------------------------------------------------
// Deterministic on-demand schedule flow tests
//
// The scheduled chain is poll (games import) -> ranking publication ->
// coalesced deploy signal. These tests drive each stage on demand — no cron
// waits, no live ESPN, no real deploy — over local fixtures and SQLite: a
// a stub ESPN scoreboard feeds the real games poll, which wakes a ranking
// worker. Observe the deploy queue without running any deployment process.
// ---------------------------------------------------------------------------

var errRanking = errors.New("ranking computation failed")

// flowDB opens the full updater schema on SQLite so a real poll can persist
// its fixture games.
func flowDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("opening sqlite: %v", err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	if err := database.MigrateSchema(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

// ncaawFlowUpdater builds a real women's basketball updater pointed at a
// stub ESPN server whose current-week scoreboard carries one completed game.
func ncaawFlowUpdater(t *testing.T, db *gorm.DB, year int64) *updater.Updater {
	t.Helper()

	const (
		gameID    = 502001
		homeID    = 21
		awayID    = 22
		groupID   = 50
		scoreHome = 74
		scoreAway = 61
	)

	summary := espn.GameInfoESPN{GamePackage: espn.GamePackage{
		Header: espn.Header{
			ID: gameID,
			Competitions: []espn.Competitions{{
				ID:       gameID,
				Date:     time.Date(int(year), time.January, 11, 19, 0, 0, 0, time.UTC).Format("2006-01-02T15:04Z"),
				ConfGame: true,
				Competitors: []espn.Competitors{
					{HomeAway: "home", ID: homeID, Score: scoreHome},
					{HomeAway: "away", ID: awayID, Score: scoreAway},
				},
				Status: espn.Status{StatusType: espn.StatusType{Name: "STATUS_FINAL", Completed: true}},
			}},
			Season: espn.Season{Year: year, Type: 2},
			Week:   11,
		},
		Boxscore: espn.Boxscore{Teams: []espn.Teams{
			{Team: espn.Team{ID: homeID}, Statistics: []espn.TeamStatistics{
				{Name: "firstDowns", DisplayValue: "0"}, {Name: "totalYards", DisplayValue: "0"},
			}},
			{Team: espn.Team{ID: awayID}, Statistics: []espn.TeamStatistics{
				{Name: "firstDowns", DisplayValue: "0"}, {Name: "totalYards", DisplayValue: "0"},
			}},
		}},
	}}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet {
			t.Errorf("unexpected ESPN request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var payload any
		switch r.URL.Path {
		case "/summary":
			payload = summary
		case "/scoreboard/conferences":
			payload = espn.ConferencesESPN{Conferences: []espn.SiteConference{
				{GroupID: groupID, Name: "NCAA Division I", ShortName: "Division I"},
			}}
		case "/scoreboard": // today and yesterday fetches: one completed game
			event := espn.SiteEvent{
				ID:     strconv.Itoa(gameID),
				Season: espn.SiteSeason{Year: year, Type: 2},
				Week:   espn.SiteWeek{Number: 11},
				Status: espn.Status{StatusType: espn.StatusType{Name: "STATUS_FINAL", Completed: true}},
				Competitions: []espn.SiteCompetition{{
					Competitors: []espn.Competitor{
						{ID: homeID, Score: scoreHome, HomeAway: "home",
							Team: espn.ScheduleTeam{ID: homeID, ConferenceID: espn.FlexInt64(groupID)}},
						{ID: awayID, Score: scoreAway, HomeAway: "away",
							Team: espn.ScheduleTeam{ID: awayID, ConferenceID: espn.FlexInt64(groupID)}},
					},
				}},
			}
			event.Competitions[0].Status = event.Status
			payload = espn.SiteScoreboardESPN{
				Leagues: []espn.SiteScoreboardLeague{{Season: espn.SiteScoreboardLeagueSeason{Year: year}}},
				Events:  []espn.SiteEvent{event},
			}
		default:
			t.Errorf("unexpected ESPN path: %s", r.URL)
			http.NotFound(w, r)
			return
		}
		if err := json.NewEncoder(w).Encode(payload); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}))
	t.Cleanup(ts.Close)

	log := zap.NewNop().Sugar()
	client := &espn.BasketballClient{Client: &espn.Client{
		MaxAttempts:    2,
		InitialBackoff: 10 * time.Millisecond,
		RequestTimeout: 5 * time.Second,
		RateLimit:      0,
		Sport:          espn.CollegeWomensBasketball,
	}}
	t.Cleanup(client.SetURLs(
		ts.URL+"/summary?event=%d",
		ts.URL+"/teams?limit=1000",
		ts.URL+"/scoreboard",
		ts.URL+"/scoreboard/conferences",
	))

	u, err := updater.NewUpdater(db, log, client)
	if err != nil {
		t.Fatalf("NewUpdater: %v", err)
	}
	return u
}

// newFlowAlerter returns an alerter wired for observation: delivery is
// stubbed (no SMTP) and counters are readable under the alerter's lock.
func newFlowAlerter(t *testing.T) *alerter {
	t.Helper()
	a := newAlerter(zap.NewNop().Sugar())
	a.to = "ops@example.com"
	a.host = "smtp.example.com"
	a.send = func([]byte) error { return nil }
	return a
}

// scheduledWomenYear aligns the fixture with the season selected by the
// real updater. The fixture needs no wall-clock wait to trigger the job.
func scheduledWomenYear(t *testing.T) int64 {
	t.Helper()
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().In(loc)
	year := int64(now.Year())
	if now.Month() >= time.November {
		year++
	}
	return year
}

func seedFlowSeason(t *testing.T, db *gorm.DB, year int64, sp sport.Sport) {
	t.Helper()
	for _, id := range []int64{21, 22} {
		name := database.TeamName{TeamID: id, Name: strconv.FormatInt(id, 10), Sport: sp}
		season := database.TeamSeason{TeamID: id, Year: year, FBS: 1, Conf: "D1", Sport: sp}
		if err := db.Create(&name).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&season).Error; err != nil {
			t.Fatal(err)
		}
	}
}

// startFlowSchedule wires the real NCAAW poll and worker pieces on demand.
func startFlowSchedule(
	t *testing.T,
	runRanking rankingRunner,
	log *zap.SugaredLogger,
) (*alerter, *deployer, func()) {
	t.Helper()

	ss := scheduledSports(true)[2].schedule
	al := newFlowAlerter(t)
	// Observe the real Trigger method's channel; don't start the consumer.
	d := &deployer{script: "not executed", trigger: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		wg.Wait()
		d.stop()
	})

	// Capacity 2 lets tests queue a probe wake behind the real one; the
	// worker still processes wakes one at a time, so the probe only runs
	// after the real wake has fully finished.
	update := make(chan bool, 2)
	ss.runRankingWorker(ctx, update, runRanking, d, al, log, &wg)
	requestRanking := ss.requestRankingFunc(update)
	return al, d, requestRanking
}

// TestScheduleFlow_PollPublishesAndTriggersDeploy proves the full scheduled
// chain with a real games poll: the fixture scoreboard's completed game is
// imported, the poll wakes the ranking worker through the real channel, the
// runner writes the latest snapshot, and the deployer gets a signal.
func TestScheduleFlow_PollPublishesAndTriggersDeploy(t *testing.T) {
	log := zap.NewNop().Sugar()
	db := flowDB(t)
	year := scheduledWomenYear(t)
	seedFlowSeason(t, db, year, sport.WomensBasketball)
	u := ncaawFlowUpdater(t, db, year)
	et := mustZone(t, "America/New_York")
	clock := clockwork.NewFakeClockAt(time.Date(2027, time.January, 11, 10, 3, 0, 0, et))
	s, err := gocron.NewScheduler(gocron.WithLocation(et), gocron.WithClock(clock))
	if err != nil {
		t.Fatal(err)
	}
	al := newFlowAlerter(t)
	d := &deployer{script: "not executed", trigger: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		if err := s.Shutdown(); err != nil {
			t.Error(err)
		}
		wg.Wait()
		d.stop()
	})
	scheduledSports(true)[2].schedule.registerJobs(ctx, s, log, u, d, al, &wg, false, false)
	s.Start()
	var gamesJob gocron.Job
	for _, job := range s.Jobs() {
		next, err := job.NextRun()
		if err != nil {
			t.Fatal(err)
		}
		if next.Equal(clock.Now().Add(4 * time.Minute)) {
			gamesJob = job // 10:07 Eastern is the first games poll at this fake time.
		}
	}
	if gamesJob == nil {
		t.Fatal("registered schedule has no games poll at 10:07 Eastern")
	}
	if err := gamesJob.RunNow(); err != nil {
		t.Fatalf("run the registered games poll: %v", err)
	}

	select {
	case <-d.trigger:
	case <-time.After(5 * time.Second):
		t.Fatal("poll and ranking did not trigger a deploy")
	}
	var rows []database.TeamWeekResult
	if err := db.Where("sport = ? AND year = ?", sport.WomensBasketball, year).Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("published %d ranking rows, want 2", len(rows))
	}
	for _, row := range rows {
		if row.Week != 11 || row.Postseason != 0 || !row.Fbs {
			t.Errorf("unexpected scheduled ranking: %+v", row)
		}
	}
	al.mu.Lock()
	defer al.mu.Unlock()
	if len(al.failures) != 0 {
		t.Errorf("failures = %v, want none (poll and ranking both succeeded)", al.failures)
	}
}

// realThenProbe returns a runner that performs the real production ranking
// once, then — on a later wake, which the serialized worker only reaches
// after the first wake fully finished — closes probe. Tests send exactly two
// wakes: the second is the deterministic completion signal for the first.
func realThenProbe(ss sportSchedule, u *updater.Updater, probe chan struct{}) rankingRunner {
	var pending atomic.Bool
	pending.Store(true)
	return func() (bool, error) {
		if pending.CompareAndSwap(true, false) {
			return ss.defaultRankingRunner(u, false, false)()
		}
		close(probe)
		return false, nil
	}
}

// TestScheduleFlow_NoOpAndUnreadyNCAAWDoNotDeploy proves that neither the
// unready season (no team_seasons rows for the scheduled year) nor the
// no-op publication (season present but no rankable games yet) triggers a
// deploy: both return published=false through the real women's runner, the
// worker treats them as success, and the deploy script never runs.
func TestScheduleFlow_NoOpAndUnreadyNCAAWDoNotDeploy(t *testing.T) {
	log := zap.NewNop().Sugar()
	ncaaw := scheduledSports(true)[2].schedule
	year := scheduledWomenYear(t)

	for name, seedMembership := range map[string]bool{
		"unready season (no team_seasons rows)": false,
		"no-op (season without rankable games)": true,
	} {
		t.Run(name, func(t *testing.T) {
			db := flowDB(t)
			if seedMembership {
				seedFlowSeason(t, db, year, sport.WomensBasketball)
			}
			u := ncaawFlowUpdater(t, db, year)
			probe := make(chan struct{})
			al, d, requestRanking := startFlowSchedule(t, realThenProbe(ncaaw, u, probe), log)

			requestRanking()
			requestRanking()
			select {
			case <-time.After(5 * time.Second):
				t.Fatal("worker did not reach the probe wake")
			case <-probe:
			}

			assertNoDeploy(t, d)
			al.mu.Lock()
			defer al.mu.Unlock()
			if len(al.failures) != 0 {
				t.Errorf("failures = %v, want none (no-op publication is a success)", al.failures)
			}
		})
	}
}

// TestScheduleFlow_RankingErrorAlertsWithoutDeploy proves a ranking failure
// wakes the alerter (failure recorded for the ranking job) while the deploy
// coalescer stays silent.
func TestScheduleFlow_RankingErrorAlertsWithoutDeploy(t *testing.T) {
	log := zap.NewNop().Sugar()
	ncaaw := scheduledSports(true)[2].schedule

	var calls atomic.Int64
	probe := make(chan struct{})
	runRanking := rankingRunner(func() (bool, error) {
		if calls.Add(1) == 1 {
			return false, errRanking
		}
		// The probe also fails: a success here would reset the alerter's
		// failure counter before the assertion below reads it.
		close(probe)
		return false, errRanking
	})

	al, d, requestRanking := startFlowSchedule(t, runRanking, log)

	requestRanking()
	requestRanking()
	select {
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not reach the probe wake")
	case <-probe:
	}

	assertNoDeploy(t, d)
	al.mu.Lock()
	defer al.mu.Unlock()
	if got := al.failures[ncaaw.Name+" ranking"]; got != 2 {
		t.Errorf("failures[%q ranking] = %d, want 2 (one per failed wake)", ncaaw.Name, got)
	}
}

// TestScheduleFlow_PollErrorAlertsWithoutRanking proves a failed games poll
// alerts its own job and never wakes the ranking worker.
func TestScheduleFlow_PollErrorAlertsWithoutRanking(t *testing.T) {
	log := zap.NewNop().Sugar()
	u := ncaawFlowUpdater(t, flowDB(t), scheduledWomenYear(t))
	ncaaw := scheduledSports(true)[2].schedule
	al := newFlowAlerter(t)
	requested := false

	// A canceled context makes the poll fail before any ESPN request.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ncaaw.pollGames(ctx, u, al, log, func() { requested = true })

	al.mu.Lock()
	games := al.failures[ncaaw.Name+" games"]
	al.mu.Unlock()
	if games != 1 {
		t.Errorf("failures[%q games] = %d, want 1", ncaaw.Name, games)
	}

	if requested {
		t.Error("failed poll requested a ranking")
	}
}

// Existing football and men's basketball jobs must still deploy after a
// successful ranking; only NCAAW distinguishes a no-publication success.
func TestDefaultRankingRunner_BaselineSuccessDeploys(t *testing.T) {
	for _, tc := range []struct {
		name  string
		sp    sport.Sport
		espn  espn.Sport
		prior bool
	}{
		{"football", sport.Football, espn.CollegeFootball, false},
		{"football with prior enabled", sport.Football, espn.CollegeFootball, true},
		{"men's basketball", sport.Basketball, espn.CollegeBasketball, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := flowDB(t)
			seedFlowSeason(t, db, 2025, tc.sp)
			if err := db.Create(&database.Game{GameID: 5001, Season: 2025, Week: 2,
				StartTime: time.Date(2025, time.November, 20, 12, 0, 0, 0, time.UTC),
				HomeID:    21, AwayID: 22, HomeScore: 28, AwayScore: 14, Sport: tc.sp,
			}).Error; err != nil {
				t.Fatal(err)
			}
			u, err := newUpdater(zap.NewNop().Sugar(), db, tc.espn)
			if err != nil {
				t.Fatal(err)
			}
			ss := sportSchedule{Name: string(tc.sp)}
			if deploy, err := ss.defaultRankingRunner(u, tc.prior, false)(); err != nil || !deploy {
				t.Errorf("successful ranking must trigger deploy; got deploy=%v, err=%v", deploy, err)
			}
		})
	}
}

func assertNoDeploy(t *testing.T, d *deployer) {
	t.Helper()
	select {
	case <-d.trigger:
		t.Error("unexpected deploy request")
	default:
	}
}
