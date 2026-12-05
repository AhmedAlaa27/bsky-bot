// Command bsky-bot generates daily Bluesky posts with Gemini and publishes
// the ones its owner approves in Telegram.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/firebase/genkit/go/genkit"
	"github.com/firebase/genkit/go/plugins/googlegenai"

	"github.com/AhmedAlaa27/bsky-bot/internal/bluesky"
	"github.com/AhmedAlaa27/bsky-bot/internal/store"
	"github.com/AhmedAlaa27/bsky-bot/internal/telegram"
	"github.com/AhmedAlaa27/bsky-bot/internal/writer"
)

// model is the Gemini model used for generation. Flash-Lite has a much higher
// free-tier daily quota than Flash; pinned to a version so it doesn't change silently.
const model = "googleai/gemini-3.5-flash-lite"

type config struct {
	telegramToken string
	ownerID       int64
	bskyHandle    string
	bskyPassword  string
	dbPath        string
}

func main() {
	// One JSON object per line on stdout: Railway reads the level from it
	// (stderr lines are all shown as errors). This also routes the standard
	// log package, used by the Telegram library, through the same handler.
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))

	if err := run(); err != nil {
		slog.Error("bot exited", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		return err
	}

	// Cancelled on Ctrl+C or SIGTERM; every component below stops with it.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	s, err := store.Open(ctx, cfg.dbPath)
	if err != nil {
		return err
	}
	defer s.Close()

	// The plugin reads GEMINI_API_KEY itself. genkit.Init starts a goroutine
	// that lives as long as ctx, so it must get the shutdown context.
	g := genkit.Init(ctx,
		genkit.WithPlugins(&googlegenai.GoogleAI{}),
		genkit.WithDefaultModel(model),
	)

	pub, err := bluesky.Login(ctx, identity.DefaultDirectory(), cfg.bskyHandle, cfg.bskyPassword)
	if err != nil {
		return err
	}

	b, err := telegram.New(cfg.telegramToken, cfg.ownerID, s, writer.New(g), pub)
	if err != nil {
		return err
	}

	slog.Info("bot started, press Ctrl+C to stop", "bluesky", cfg.bskyHandle, "model", model)
	b.Start(ctx) // blocks until ctx is cancelled, then waits for running handlers
	slog.Info("bot stopped")
	return nil
}

// loadConfig reads settings from the environment. Error messages name the
// variables but never include their values.
func loadConfig(getenv func(string) string) (config, error) {
	required := []string{"TELEGRAM_TOKEN", "TELEGRAM_OWNER_ID", "GEMINI_API_KEY", "BSKY_HANDLE", "BSKY_APP_PASSWORD", "DB_PATH"}
	var missing []string
	for _, k := range required {
		if getenv(k) == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return config{}, fmt.Errorf("missing environment variables: %s", strings.Join(missing, ", "))
	}
	owner, err := strconv.ParseInt(getenv("TELEGRAM_OWNER_ID"), 10, 64)
	if err != nil {
		return config{}, errors.New("TELEGRAM_OWNER_ID must be your numeric Telegram user ID")
	}
	return config{
		telegramToken: getenv("TELEGRAM_TOKEN"),
		ownerID:       owner,
		bskyHandle:    getenv("BSKY_HANDLE"),
		bskyPassword:  getenv("BSKY_APP_PASSWORD"),
		dbPath:        getenv("DB_PATH"),
	}, nil
}
