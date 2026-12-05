# bsky-bot

A small Go bot that writes three developer-focused posts a day with Gemini, sends
them to you on Telegram for approval, and publishes the ones you approve to Bluesky.

```text
You ──/generate──▶ Telegram bot ──▶ Gemini (3 drafts) ──▶ SQLite (pending)
                        │
                        └──▶ 3 Telegram messages with ✅ Approve / ❌ Reject
                                         │
                              Approve ───┴──▶ Bluesky post ──▶ SQLite (posted)
```

## Features

- **One command a day:** send `/generate` and get one post for each category:
  *Go*, *Web development* and *AI-assisted development*.
- **Human in the loop:** nothing reaches Bluesky until you tap **Approve**.
- **Owner only:** updates from any other Telegram user are ignored silently.
- **Safe to tap twice:** a post is published at most once, even if you tap
  Approve repeatedly or concurrently.
- **Survives restarts:** all state lives in SQLite, so buttons on old messages keep working.
- **Retries busy models:** temporary Gemini errors (such as `503 UNAVAILABLE`) are
  retried with exponential backoff and jitter.
- **Structured logs** with `log/slog`. Secrets are never logged.

## Tech stack

| Concern | Library |
| --- | --- |
| Telegram | [`github.com/go-telegram/bot`](https://github.com/go-telegram/bot) (long polling) |
| LLM | [Genkit for Go](https://genkit.dev/docs/go/get-started/) + `googlegenai` plugin, model `gemini-3.5-flash-lite` |
| Bluesky | [`github.com/bluesky-social/indigo`](https://github.com/bluesky-social/indigo) (`atclient`, app password login) |
| Database | [`modernc.org/sqlite`](https://pkg.go.dev/modernc.org/sqlite) (pure Go, no cgo) via `database/sql` |
| Tests | standard `testing`, `net/http/httptest`, [`go.uber.org/goleak`](https://github.com/uber-go/goleak) |

No web framework and no scheduler: the bot runs its Telegram long-polling loop and nothing else.

## Requirements

- Go **1.27.4** or later (see `go.mod`)
- A Telegram account
- A Google AI Studio account (Gemini API key; the free tier is enough)
- A Bluesky account (a separate test account is recommended while trying it out)

## Setup

### 1. Get the credentials

| Variable | Where to get it |
| --- | --- |
| `TELEGRAM_TOKEN` | Create a bot with [@BotFather](https://t.me/BotFather) (`/newbot`). |
| `TELEGRAM_OWNER_ID` | Your **numeric** Telegram user ID, e.g. from [@userinfobot](https://t.me/userinfobot). Only this user can use the bot. |
| `GEMINI_API_KEY` | Google AI Studio → API keys. |
| `BSKY_HANDLE` | Your Bluesky handle, e.g. `yourname.bsky.social`. |
| `BSKY_APP_PASSWORD` | Bluesky → Settings → Privacy and Security → App Passwords. **Never use your main password.** |
| `DB_PATH` | Path of the SQLite file to create, e.g. `bot.db`. |

### 2. Create `.env`

```dotenv
TELEGRAM_TOKEN=
TELEGRAM_OWNER_ID=
GEMINI_API_KEY=
BSKY_HANDLE=
BSKY_APP_PASSWORD=
DB_PATH=bot.db
```

`.env`, `*.db` (and its `-wal`/`-shm` files) and `bot.log` are listed in `.gitignore`.

### 3. (Optional) Add the command to Telegram's menu

In @BotFather send `/setcommands`, pick your bot and send:

```text
generate - Generate today's 3 posts
```

## Running

The program reads plain environment variables; it does not load `.env` itself.
Export the file into your shell first:

```bash
set -a; source .env; set +a
```

```bash
go run .
```

To also keep a log file:

```bash
go run . 2>&1 | tee -a bot.log
```

You should see:

```json
{"time":"…","level":"INFO","msg":"bot started, press Ctrl+C to stop","bluesky":"yourname.bsky.social","model":"googleai/gemini-3.5-flash-lite"}
```

Stop it with **Ctrl+C**. Running handlers finish before the program exits.

To build a binary instead:

```bash
go build -o bsky-bot .
```

## Usage

1. Send `/generate` to your bot.
2. The bot replies with three messages, one per category, each with **✅ Approve** and **❌ Reject**.
3. Tap **Approve** to publish that post to Bluesky, or **Reject** to discard it.

| Situation | What you see |
| --- | --- |
| Post published | Short notice: `Posted ✅` |
| Post rejected | Short notice: `Rejected` |
| Button tapped again | Alert: `Already handled` |
| Bluesky fails | Alert with the error; the post stays pending, so tap **Approve** again to retry |
| `/generate` sent twice in a day | `Today's posts were already generated.` (no Gemini call is made) |
| Gemini fails after all retries | `❌ generate posts: …`; nothing is saved, so send `/generate` again |

Rules the bot enforces:

- **One post per category per day.** The day uses the server's local time.
- **At most 300 characters per post.** This is Bluesky's limit. The bot counts runes,
  which is never looser than Bluesky's grapheme count. The model is asked for 280.
- **Plain text only.** Links and mentions are not turned into clickable facets.

## Configuration in code

| What | Where |
| --- | --- |
| Gemini model | `model` constant in `main.go` |
| Post style and tone | `systemPrompt` in `internal/writer/writer.go` |
| Categories | seed `INSERT` in `schema`, `internal/store/store.go` |
| Retry policy | `middleware.Retry{}` in `writer.New` (defaults: 3 retries, 1s initial delay, ×2 backoff, jitter) |

## Project layout

```text
.
├── main.go                  config from env, wiring, graceful shutdown
├── GOALS.md                 goals and definition of done (incl. manual E2E checklist)
└── internal/
    ├── store/               SQLite schema, categories and post state transitions
    ├── writer/              Genkit/Gemini call, prompt, output validation, retry
    ├── bluesky/             app-password login and post publishing
    └── telegram/            owner check, /generate, Approve/Reject handlers
```

`main.go` follows the "command plus `internal/` packages" layout from
[Organizing a Go module](https://go.dev/doc/modules/layout).

## How it works

### Data model

```sql
categories (id, name UNIQUE)
posts (
  id, category_id → categories.id, day 'YYYY-MM-DD', text,
  status  -- pending | publishing | posted | rejected
  bsky_uri,
  UNIQUE (category_id, day)   -- one post per category per day
)
```

### Post lifecycle

```text
pending ──Approve──▶ publishing ──success──▶ posted
   │                     │
   │                     └──failure──▶ pending   (retry possible)
   └──Reject──▶ rejected
```

Every transition is one conditional `UPDATE … WHERE status = '<expected>'`.
`go-telegram/bot` runs each handler in its own goroutine, so two quick taps can
race. Only the first `pending → publishing` claim succeeds, and the second tap
gets `Already handled`.

### Concurrency and shutdown

- The bot starts no goroutines of its own. The Telegram library owns them.
- `main` creates a `signal.NotifyContext` and passes it to every component,
  including `genkit.Init`, whose internal signal goroutine lives as long as that context.
- SQLite pragmas (`busy_timeout`, WAL, `foreign_keys`) are set in the DSN so
  every pooled connection gets them. Write transactions use `_txlock=immediate`.

## Logging

Logs go to stdout as JSON, one object per line (`log/slog` JSON handler), so
Railway shows each line with its real level and you can filter with queries like `@level:error`:

```json
{"time":"2026-12-04T11:27:52Z","level":"INFO","msg":"generate requested","day":"2026-12-04"}
{"time":"2026-12-04T11:27:55Z","level":"INFO","msg":"posts saved","day":"2026-12-04","post_ids":[1,2,3]}
{"time":"2026-12-04T11:27:55Z","level":"INFO","msg":"post published","post_id":1,"uri":"at://did:plc:…/app.bsky.feed.post/…"}
{"time":"2026-12-04T11:27:55Z","level":"WARN","msg":"ignored update from another user","user_id":123456}
{"time":"2026-12-04T11:27:58Z","level":"ERROR","msg":"generate failed","day":"2026-12-04","took":9100000000,"err":"generate posts: …"}
```

Locally, pipe through [`jq`](https://jqlang.org/) for readable output: `go run . | jq`.

Individual retry attempts are logged by Genkit at debug level only. You see the final outcome.

## Testing

```bash
go vet ./...
```

```bash
go test -race -cover ./...
```

- Unit tests never call real services:
  - Gemini is replaced by a fake model registered with `genkit.DefineModelAction`.
  - Bluesky is a fake PDS on `httptest`, resolved through `identity.MockDirectory`.
  - Telegram is a fake Bot API server reached with `bot.WithServerURL`.
- SQLite tests use a real file under `t.TempDir()`, not `:memory:`, because each
  pooled connection to `:memory:` gets its own empty database.
- `goleak.VerifyTestMain` guards every package that starts goroutines.
- The project targets **≥ 80% statement coverage** overall.

End-to-end checks against the real services are a manual checklist (F1–F10) in [GOALS.md](GOALS.md).

## Troubleshooting

| Symptom | Cause and fix |
| --- | --- |
| `missing environment variables: …` | `.env` not exported into the shell. Run `set -a; source .env; set +a` first. |
| `TELEGRAM_OWNER_ID must be your numeric Telegram user ID` | Use the number from @userinfobot, not your `@username`. |
| Bot ignores your messages | `TELEGRAM_OWNER_ID` doesn't match your account. Check the `WARN ignored update … user_id=` log line for the ID the bot actually sees. |
| `Error 503 … high demand` | Gemini is temporarily overloaded. The bot already retried 3 times. Wait and send `/generate` again, or change `model` in `main.go`. |
| `Error 429 … RESOURCE_EXHAUSTED` | Daily or per-minute free-tier quota used up. Limits are per Google Cloud project, not per key. Check AI Studio. |
| `login as …` error at startup | Wrong handle or app password, or the app password was revoked. |
| A post is stuck in `publishing` | The program stopped between publishing and saving. Check Bluesky, then fix the row by hand: `UPDATE posts SET status='pending' WHERE id=…;` (or `'posted'`). |

## Known limitations

These are deliberate simplifications. Most are marked with a `ponytail:` comment in the code.

- Length is checked in runes, so some emoji-heavy posts that would fit Bluesky are rejected.
- If sending a Telegram message fails, that post stays pending without buttons.
- Previous posts are not given to the model, so ideas can repeat over time.
- No migration tool. The schema is created with `CREATE TABLE IF NOT EXISTS`.
- No automatic recovery for posts left in `publishing` by a crash.
