package main

import (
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
	var fcs, rating, marginRating, apWeights bool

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

			// Reject invalid combinations before loading ranking data.
			if apWeights {
				if !marginRating {
					return fmt.Errorf("--ap-weights requires --margin-rating: it only reweights the "+
						"margin-strength preview's composite (e.g. %s --margin-rating --ap-weights)", use)
				}
				if fcs {
					return fmt.Errorf("--ap-weights is FBS only and does not combine with --fcs: " +
						"the AP poll ranks the FBS field")
				}
				if rating {
					return fmt.Errorf("--ap-weights has no composite to weight alongside --rating: the " +
						"standalone margin-points table ignores composite weights")
				}
			}

			opts := load.Options{DB: db, Sport: sp, Year: year, Week: week, Fcs: fcs}
			var in ranking.Input
			if marginRating {
				in, err = loadMarginInput(opts)
			} else {
				in, err = load.Input(opts)
			}
			if err != nil {
				return err
			}
			var weightsLabel string
			if apWeights {
				// Use the resolved ranking window, not the requested week.
				weights, label := apCompositeWeights(in)
				in.Weights, weightsLabel = &weights, label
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

			if in.Weights != nil {
				fmt.Fprintf(os.Stderr,
					"AP-aligned composite weights (%s): record %.1f%%, margin %.1f%%, SOS %.1f%%\n",
					weightsLabel, in.Weights.Record*100, in.Weights.Strength*100, in.Weights.SOS*100)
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
		// with --fcs it rates the exact FCS field from the FCS-only donor
		// history, and by default it rates the exact FBS field. It does not
		// exist for the basketball commands (they have no division split).
		cmd.Flags().BoolVar(&marginRating, "margin-rating", false,
			"substitute division margin-strength points for the composite's 40% strength slot "+
				"(FBS by default, FCS with --fcs; pure preview)")
		// The AP-aligned weight ramp only reweights the margin-strength
		// preview's composite, so it is registered beside --margin-rating,
		// football-only like the FCS switch.
		cmd.Flags().BoolVar(&apWeights, "ap-weights", false,
			"reweight the --margin-rating composite to the AP-aligned weekly ramp "+
				"(30/60/10 early through 55/20/25 final; FBS only; pure preview)")
	}

	return cmd
}
