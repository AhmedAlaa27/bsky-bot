# Goals

The bot runs every flow end to end against real Telegram, Gemini and Bluesky,
every check below passes, and the code stays small enough to read in one sitting.

## Done means

1. `golangci-lint run && go test -race -cover ./...` passes.
2. Every manual E2E scenario (F1–F10) is checked off once.

## 1. Functional: manual E2E checklist

Run against the real services, preferably with a separate Bluesky test account.

- [ ] **F1** — `/generate` saves 3 posts as `pending` and sends 3 Telegram messages with Approve/Reject buttons.
- [ ] **F2** — Approve publishes the post to Bluesky, sets status `posted` and stores its URI.
- [ ] **F3** — Reject sets status `rejected`; nothing is posted.
- [ ] **F4** — `/generate` from any other Telegram user is ignored; no Gemini call is made.
- [ ] **F5** — A second `/generate` on the same day is refused; no new posts are created.
- [ ] **F6** — Tapping Approve twice publishes the post only once.
- [ ] **F7** — A Gemini or Bluesky failure sends an error message in Telegram, leaves the status unchanged, does not crash, and can be retried.
- [ ] **F8** — A generated post over 300 graphemes is rejected before it reaches Telegram.
- [ ] **F9** — After a restart, `pending` posts can still be approved (state lives in SQLite).
- [ ] **F10** — Ctrl+C shuts down cleanly with no goroutines left running.

## 2. Simplicity

- `go vet ./...` and `golangci-lint run` are clean.
- Cognitive complexity per function ≤ 15 (`gocognit`).
- Interfaces live in the package that uses them, and only where a test needs a fake.
- Dependencies limited to: go-telegram/bot, indigo, Genkit, modernc.org/sqlite, and goleak (tests only).

## 3. Go concurrency practices

- `go test -race ./...` passes.
- `goleak.VerifyTestMain(m)` in every package that starts goroutines.
- `context.Context` is the first parameter and is never stored in a struct.
- Every goroutine has an obvious exit; if not obvious, the exit condition is documented.

## 4. Tests

- Table-driven tests with `t.Run` for every function that has logic.
- Unit tests never call real APIs; HTTP clients are tested against `httptest.NewServer`.
- Database code is tested against in-memory SQLite (`:memory:`).
- Statement coverage (`go test -cover`) ≥ **80%**.
