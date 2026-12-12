package game

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/robby-barton/stats-go/internal/espn"
)

func setupGameTestServer(t *testing.T) *httptest.Server {
	t.Helper()

	mux := http.NewServeMux()

	mux.HandleFunc("/apis/site/v2/sports/football/college-football/summary", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(espn.GameInfoESPN{
			GamePackage: espn.GamePackage{
				Header: espn.Header{
					ID: 1001,
					Competitions: []espn.Competitions{
						{
							ID:       1001,
							Date:     "2023-09-02T23:00Z",
							ConfGame: true,
							Competitors: []espn.Competitors{
								{HomeAway: "home", ID: 10, Score: 28},
								{HomeAway: "away", ID: 20, Score: 14},
							},
						},
					},
					Season: espn.Season{Year: 2023, Type: 2},
					Week:   1,
				},
				Boxscore: espn.Boxscore{Teams: []espn.Teams{{
					Team: espn.Team{ID: 10},
					Statistics: []espn.TeamStatistics{
						{Name: "firstDowns", DisplayValue: "18"},
						{Name: "unmappedFootballStat", DisplayValue: "7"},
					},
				}}},
			},
		}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})

	// site.api scoreboard endpoint for the current-week games fetch
	const scoreboardPath = "/apis/site/v2/sports/football/college-football/scoreboard"
	mux.HandleFunc(scoreboardPath, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(espn.SiteScoreboardESPN{
			Leagues: []espn.SiteScoreboardLeague{{Season: espn.SiteScoreboardLeagueSeason{Year: 2023}}},
			Season:  espn.SiteSeason{Year: 2023, Type: 2},
			Week:    espn.SiteWeek{Number: 1},
			Events: []espn.SiteEvent{
				{
					ID:     "1001",
					Status: espn.Status{StatusType: espn.StatusType{Name: "STATUS_FINAL", Completed: true}},
					Competitions: []espn.SiteCompetition{{
						Status: espn.Status{StatusType: espn.StatusType{Name: "STATUS_FINAL", Completed: true}},
						Competitors: []espn.Competitor{
							{ID: 10, Team: espn.ScheduleTeam{ID: 10, ConferenceID: espn.FlexInt64(100)}, Score: 28, HomeAway: "home"},
							{ID: 20, Team: espn.ScheduleTeam{ID: 20, ConferenceID: espn.FlexInt64(100)}, Score: 14, HomeAway: "away"},
						},
					}},
				},
				{
					ID:     "1002",
					Status: espn.Status{StatusType: espn.StatusType{Name: "STATUS_FINAL", Completed: true}},
					Competitions: []espn.SiteCompetition{{
						Status: espn.Status{StatusType: espn.StatusType{Name: "STATUS_FINAL", Completed: true}},
						Competitors: []espn.Competitor{
							{ID: 30, Team: espn.ScheduleTeam{ID: 30, ConferenceID: espn.FlexInt64(200)}, Score: 21, HomeAway: "home"},
							{ID: 40, Team: espn.ScheduleTeam{ID: 40, ConferenceID: espn.FlexInt64(200)}, Score: 10, HomeAway: "away"},
						},
					}},
				},
			},
		}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})

	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts
}

func overrideGameURLs(t *testing.T, client *espn.Client, serverURL string) {
	t.Helper()
	t.Cleanup(client.SetURLs(
		serverURL+"/apis/site/v2/sports/football/college-football/summary?event=%d",
		serverURL+"/apis/site/v2/sports/football/college-football/teams?limit=1000",
		serverURL+"/apis/site/v2/sports/football/college-football/scoreboard",
		"",
	))
}

// newTestClient returns a football client with fast retry settings for tests.
func newTestClient() *espn.FootballClient {
	return &espn.FootballClient{Client: &espn.Client{
		MaxAttempts:    2,
		InitialBackoff: 10 * time.Millisecond,
		RequestTimeout: 1 * time.Second,
		RateLimit:      0,
		Sport:          espn.CollegeFootball,
	}}
}

func setupBasketballTestServer(t *testing.T) *httptest.Server {
	t.Helper()

	mux := http.NewServeMux()

	summary := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(espn.GameInfoESPN{
			GamePackage: espn.GamePackage{
				Header: espn.Header{
					ID: 2001,
					Competitions: []espn.Competitions{
						{
							ID:       2001,
							Date:     "2024-01-06T19:00Z",
							ConfGame: true,
							Competitors: []espn.Competitors{
								{HomeAway: "home", ID: 30, Score: 78},
								{HomeAway: "away", ID: 40, Score: 65},
							},
						},
					},
					Season: espn.Season{Year: 2024, Type: 2},
					Week:   10,
				},
				Boxscore: espn.Boxscore{Teams: []espn.Teams{
					{
						Team: espn.Team{ID: 30},
						Statistics: []espn.TeamStatistics{
							{Name: "fieldGoalsMade-fieldGoalsAttempted", DisplayValue: "30-60"},
							{Name: "totalRebounds", DisplayValue: "38"},
						},
					},
					{
						Team: espn.Team{ID: 40},
						Statistics: []espn.TeamStatistics{
							{Name: "assists", DisplayValue: "11"},
							{Name: "fieldGoalPct", DisplayValue: "41.2"},
						},
					},
				}},
			},
		}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}
	mux.HandleFunc("/apis/site/v2/sports/basketball/mens-college-basketball/summary", summary)
	mux.HandleFunc("/apis/site/v2/sports/basketball/womens-college-basketball/summary", summary)

	// site.api scoreboard for the current-week games fetch (per-day walk);
	// every single-day request returns the same two final games.
	mux.HandleFunc("/apis/site/v2/sports/basketball/mens-college-basketball/scoreboard",
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			final := espn.Status{StatusType: espn.StatusType{Name: "STATUS_FINAL", Completed: true}}
			if err := json.NewEncoder(w).Encode(espn.SiteScoreboardESPN{
				Leagues: []espn.SiteScoreboardLeague{{Season: espn.SiteScoreboardLeagueSeason{Year: 2024}}},
				Events: []espn.SiteEvent{
					{ID: "2001", Status: final, Competitions: []espn.SiteCompetition{{Status: final, Competitors: []espn.Competitor{
						{ID: 30, Team: espn.ScheduleTeam{ID: 30, ConferenceID: espn.FlexInt64(300)}, Score: 78, HomeAway: "home"},
						{ID: 40, Team: espn.ScheduleTeam{ID: 40, ConferenceID: espn.FlexInt64(400)}, Score: 65, HomeAway: "away"},
					}}}},
					{ID: "2002", Status: final, Competitions: []espn.SiteCompetition{{Status: final, Competitors: []espn.Competitor{
						{ID: 50, Team: espn.ScheduleTeam{ID: 50, ConferenceID: espn.FlexInt64(300)}, Score: 70, HomeAway: "home"},
						{ID: 60, Team: espn.ScheduleTeam{ID: 60, ConferenceID: espn.FlexInt64(400)}, Score: 68, HomeAway: "away"},
					}}}},
				},
			}); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
		})

	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts
}

func TestGetSingleGame_Basketball(t *testing.T) {
	ts := setupBasketballTestServer(t)
	for _, tc := range []struct {
		sport espn.Sport
		slug  string
	}{
		{espn.CollegeBasketball, "mens-college-basketball"},
		{espn.CollegeWomensBasketball, "womens-college-basketball"},
	} {
		t.Run(string(tc.sport.DBSport()), func(t *testing.T) {
			client := &espn.BasketballClient{Client: &espn.Client{
				MaxAttempts:    2,
				InitialBackoff: 10 * time.Millisecond,
				RequestTimeout: 1 * time.Second,
				Sport:          tc.sport,
			}}
			t.Cleanup(client.SetURLs(
				ts.URL+"/apis/site/v2/sports/basketball/"+tc.slug+"/summary?event=%d",
				"", "", "",
			))
			core, logs := observer.New(zap.WarnLevel)

			parsed, err := GetSingleGame(t.Context(), client, zap.New(core).Sugar(), 2001)
			if err != nil {
				t.Fatalf("GetSingleGame: %v", err)
			}
			info := parsed.Info
			if info.GameID != 2001 || info.HomeID != 30 || info.HomeScore != 78 || info.AwayID != 40 || info.AwayScore != 65 {
				t.Errorf("game = %+v, want game 2001: team 30 (78) vs team 40 (65)", info)
			}
			wantTeams := []TeamGameStats{
				{GameID: 2001, TeamID: 30, Score: 78},
				{GameID: 2001, TeamID: 40, Score: 65},
			}
			if !slices.Equal(parsed.TeamStats, wantTeams) {
				t.Errorf("team stats = %+v, want score-only rows %+v", parsed.TeamStats, wantTeams)
			}
			if len(parsed.PassingStats)+len(parsed.RushingStats)+len(parsed.ReceivingStats) != 0 {
				t.Error("basketball game has football player stats")
			}
			if logs.Len() != 0 {
				t.Errorf("unused basketball box score should not warn: %v", logs.All())
			}
		})
	}
}

func TestGetCurrentWeekGames_Basketball(t *testing.T) {
	ts := setupBasketballTestServer(t)
	client := &espn.BasketballClient{Client: &espn.Client{
		MaxAttempts:    2,
		InitialBackoff: 10 * time.Millisecond,
		RequestTimeout: 1 * time.Second,
		RateLimit:      0,
		Sport:          espn.CollegeBasketball,
	}}
	t.Cleanup(client.SetURLs(
		ts.URL+"/apis/site/v2/sports/basketball/mens-college-basketball/summary?event=%d",
		ts.URL+"/apis/site/v2/sports/basketball/mens-college-basketball/teams?limit=1000",
		ts.URL+"/apis/site/v2/sports/basketball/mens-college-basketball/scoreboard",
		"",
	))

	games, err := GetCurrentWeekGames(context.Background(), client)
	if err != nil {
		t.Fatalf("GetCurrentWeekGames: %v", err)
	}

	// Basketball has only 1 group (D1Basketball), so no dedup needed.
	// Fixture returns 2 final games.
	if len(games) != 2 {
		t.Fatalf("len(games) = %d, want 2", len(games))
	}

	ids := map[int64]bool{}
	for _, g := range games {
		ids[g.ID] = true
	}
	if !ids[2001] || !ids[2002] {
		t.Errorf("expected game IDs 2001 and 2002, got %v", ids)
	}
}

func TestCombineGames(t *testing.T) {
	list1 := []espn.Game{
		{ID: 100},
		{ID: 200},
		{ID: 300},
	}
	list2 := []espn.Game{
		{ID: 200},
		{ID: 400},
	}

	result := combineGames([][]espn.Game{list1, list2})

	if len(result) != 4 {
		t.Fatalf("len(result) = %d, want 4", len(result))
	}

	ids := map[int64]bool{}
	for _, g := range result {
		ids[g.ID] = true
	}
	for _, want := range []int64{100, 200, 300, 400} {
		if !ids[want] {
			t.Errorf("missing game ID %d", want)
		}
	}
}

func TestGetSingleGame(t *testing.T) {
	ts := setupGameTestServer(t)
	client := newTestClient()
	overrideGameURLs(t, client.Client, ts.URL)
	core, logs := observer.New(zap.WarnLevel)
	parsed, err := GetSingleGame(t.Context(), client, zap.New(core).Sugar(), 1001)
	if err != nil {
		t.Fatalf("GetSingleGame: %v", err)
	}

	if parsed.Info.GameID != 1001 {
		t.Errorf("GameID = %d, want 1001", parsed.Info.GameID)
	}
	if parsed.Info.HomeID != 10 {
		t.Errorf("HomeID = %d, want 10", parsed.Info.HomeID)
	}
	if parsed.Info.AwayID != 20 {
		t.Errorf("AwayID = %d, want 20", parsed.Info.AwayID)
	}
	if parsed.Info.HomeScore != 28 {
		t.Errorf("HomeScore = %d, want 28", parsed.Info.HomeScore)
	}
	if parsed.Info.AwayScore != 14 {
		t.Errorf("AwayScore = %d, want 14", parsed.Info.AwayScore)
	}
	if !parsed.Info.ConfGame {
		t.Error("ConfGame = false, want true")
	}
	if parsed.Info.Season != 2023 {
		t.Errorf("Season = %d, want 2023", parsed.Info.Season)
	}
	if parsed.Info.Week != 1 {
		t.Errorf("Week = %d, want 1", parsed.Info.Week)
	}
	if len(parsed.TeamStats) != 2 || parsed.TeamStats[0].FirstDowns != 18 {
		t.Errorf("football team stats = %+v, want 18 home first downs", parsed.TeamStats)
	}
	if logs.FilterMessage(`game 1001: unrecognized team stat "unmappedFootballStat"`).Len() != 1 {
		t.Errorf("missing warning for unknown football stat: %v", logs.All())
	}
}

func TestGetCurrentWeekGames(t *testing.T) {
	ts := setupGameTestServer(t)
	client := newTestClient()
	overrideGameURLs(t, client.Client, ts.URL)
	games, err := GetCurrentWeekGames(context.Background(), client)
	if err != nil {
		t.Fatalf("GetCurrentWeekGames: %v", err)
	}

	// Both FBS and FCS calls return the same 2 games from our fixture,
	// but combineGames deduplicates them
	if len(games) != 2 {
		t.Fatalf("len(games) = %d, want 2", len(games))
	}

	ids := map[int64]bool{}
	for _, g := range games {
		ids[g.ID] = true
	}
	if !ids[1001] || !ids[1002] {
		t.Errorf("expected game IDs 1001 and 1002, got %v", ids)
	}
}
