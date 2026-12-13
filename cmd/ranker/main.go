package main

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"gorm.io/gorm"

	"github.com/robby-barton/stats-go/internal/config"
	"github.com/robby-barton/stats-go/internal/database"
	"github.com/robby-barton/stats-go/internal/ranking"
	"github.com/robby-barton/stats-go/internal/ranking/load"
	sportpkg "github.com/robby-barton/stats-go/internal/sport"
)

func main() {
	os.Exit(run())
}

func run() int {
	cfg, err := config.SetupConfig()
	if err != nil {
		panic(err)
	}

	db, err := database.NewDatabase(cfg.DBParams)
	if err != nil {
		panic(err)
	}
	sqlDB, _ := db.DB()
	defer sqlDB.Close()

	rootCmd := rootCommand(db)

	// Cobra prints the error itself (SilenceErrors is not set), so just map
	// failures to a non-zero exit status for cron/deploy scripts.
	if err := rootCmd.Execute(); err != nil {
		return 1
	}
	return 0
}

// rootCommand wires the full ranker CLI onto the given database, so tests
// can exercise the real command surface against a seeded SQLite DB.
func rootCommand(db *gorm.DB) *cobra.Command {
	rootCmd := &cobra.Command{
		Use:   "ranker",
		Short: "College sports computer ranking calculator",
	}
	rootCmd.SilenceUsage = true

	rootCmd.AddCommand(
		sportRankCmd(db, "ncaaf", true),
		sportRankCmd(db, "ncaam", false),
		sportRankCmd(db, "ncaaw", false),
	)
	return rootCmd
}

func sportRankCmd(db *gorm.DB, sport string, hasFCS bool) *cobra.Command {
	var year, week int64
	var top int
	var fcs, rating, fbsMargin bool

	var use, short string
	switch sport {
	case "ncaam":
		use, short = "ncaam", "Calculate NCAA men's basketball rankings"
	case "ncaaw":
		use, short = "ncaaw", "Calculate NCAA women's basketball rankings"
	default:
		use, short = "ncaaf", "Calculate NCAA football rankings"
	}

	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		RunE: func(_ *cobra.Command, _ []string) error {
			sp, err := sportpkg.Parse(sport)
			if err != nil {
				return err
			}
			if fbsMargin && fcs {
				return errors.New("--fbs-margin-rating rates the exact FBS field and cannot be combined with --fcs")
			}

			opts := load.Options{DB: db, Sport: sp, Year: year, Week: week, Fcs: fcs}
			var in ranking.Input
			if fbsMargin {
				in, err = loadMarginInput(opts)
			} else {
				in, err = load.Input(opts)
			}
			if err != nil {
				return err
			}
			r, err := ranking.NewRanker(in)
			if err != nil {
				return err
			}

			start := time.Now()
			div, err := r.CalculateRanking()
			duration := time.Since(start)
			if err != nil {
				return err
			}

			// sanitize input
			if top <= 0 || top > len(div) {
				top = len(div)
			}

			if rating {
				r.PrintSRS(div, top)
			} else {
				r.PrintRankings(div, top)
			}
			fmt.Fprintf(os.Stderr, "%s\n", duration)
			return nil
		},
	}

	cmd.Flags().Int64VarP(&year, "year", "y", 0, "ranking year")
	cmd.Flags().Int64VarP(&week, "week", "w", 0, "ranking week")
	cmd.Flags().IntVarP(&top, "top", "t", 0, "print top N teams")
	cmd.Flags().BoolVarP(&rating, "rating", "r", false, "print rating")
	if hasFCS {
		cmd.Flags().BoolVarP(&fcs, "fcs", "f", false, "rank FCS")
		// The margin-strength preview is football-only like the FCS switch:
		// its rated field is the exact FBS set, so it cannot coexist with
		// --fcs and does not exist for the basketball commands.
		cmd.Flags().BoolVar(&fbsMargin, "fbs-margin-rating", false,
			"substitute FBS margin-strength points for the composite's 40% strength slot")
	}

	return cmd
}
