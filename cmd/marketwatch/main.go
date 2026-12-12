package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/urfave/cli/v3"

	"marketwatch/internal/monitor"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(os.Args[1:], logger); err != nil {
		logger.Error("check_failed", "reason", err.Error())
		os.Exit(1)
	}
}
func run(args []string, logger *slog.Logger) error {
	if len(args) == 0 {
		return errors.New("usage: marketwatch check [--config /config/config.yaml] [--dry-run]")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	app := &cli.Command{
		Name:  "marketwatch",
		Usage: "Check market rules and notify through Pushover",
		Action: func(context.Context, *cli.Command) error {
			return errors.New("usage: marketwatch check [options]")
		},
		Commands: []*cli.Command{{
			Name:  "check",
			Usage: "Evaluate rules once",
			Flags: []cli.Flag{
				&cli.StringFlag{Name: "config", Value: "/config/config.yaml", Usage: "rules YAML", Sources: cli.EnvVars("MARKETWATCH_CONFIG")},
				&cli.BoolFlag{Name: "dry-run", Usage: "preview without sending or writing", Sources: cli.EnvVars("MARKETWATCH_DRY_RUN")},
			},
			Action: func(ctx context.Context, cmd *cli.Command) error {
				if cmd.Args().Len() != 0 {
					return errors.New("unexpected positional arguments")
				}
				config := cmd.String("config")
				if config == "" {
					return errors.New("config path must be nonempty")
				}
				ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
				defer cancel()
				return monitor.New(logger).Run(ctx, monitor.Options{
					ConfigPath: config, DryRun: cmd.Bool("dry-run"),
					Token: os.Getenv("PUSHOVER_APP_TOKEN"), User: os.Getenv("PUSHOVER_USER_KEY"),
					HealthchecksPingURL: os.Getenv("HEALTHCHECKS_PING_URL"),
					MarketProvider:      os.Getenv("MARKETWATCH_PROVIDER"),
					CoinGeckoDemoAPIKey: os.Getenv("COINGECKO_DEMO_API_KEY"),
				})
			},
		}},
	}
	return app.Run(ctx, append([]string{"marketwatch"}, args...))
}
