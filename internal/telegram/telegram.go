// Package telegram is the owner-only Telegram interface: /generate creates
// today's posts, Approve/Reject buttons publish or discard each one, and
// /report shows the engagement of recent posts.
package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/AhmedAlaa27/bsky-bot/internal/bluesky"
	"github.com/AhmedAlaa27/bsky-bot/internal/store"
)

// Writer generates one post per category.
type Writer interface {
	Write(ctx context.Context, cats []store.Category) ([]store.Post, error)
}

// Publisher publishes posts and reads their engagement.
type Publisher interface {
	Publish(ctx context.Context, text string) (string, error)
	Engagement(ctx context.Context, uris []string) (map[string]bluesky.Engagement, error)
}

const (
	approvePrefix = "approve:"
	rejectPrefix  = "reject:"

	// maxAnswerRunes is Telegram's limit for answerCallbackQuery text.
	maxAnswerRunes = 200

	// reportDays is how far back /report looks. 7 days of 3 posts stays
	// under the 25 posts Bluesky returns per request.
	reportDays = 7
)

type handlers struct {
	owner  int64
	store  *store.Store
	writer Writer
	pub    Publisher
}

// New creates the bot and registers its handlers. Run it with b.Start(ctx).
// The library runs each handler in its own goroutine; the store's
// conditional updates keep concurrent taps on the same post safe.
func New(token string, owner int64, s *store.Store, w Writer, p Publisher, opts ...bot.Option) (*bot.Bot, error) {
	h := &handlers{owner: owner, store: s, writer: w, pub: p}
	opts = append(opts,
		bot.WithMiddlewares(h.onlyOwner),
		bot.WithDefaultHandler(func(context.Context, *bot.Bot, *models.Update) {}), // ignore everything else
	)
	b, err := bot.New(token, opts...)
	if err != nil {
		return nil, fmt.Errorf("create telegram bot: %w", err)
	}
	b.RegisterHandler(bot.HandlerTypeMessageText, "generate", bot.MatchTypeCommandStartOnly, h.generate)
	b.RegisterHandler(bot.HandlerTypeMessageText, "report", bot.MatchTypeCommandStartOnly, h.report)
	b.RegisterHandler(bot.HandlerTypeCallbackQueryData, approvePrefix, bot.MatchTypePrefix, h.approve)
	b.RegisterHandler(bot.HandlerTypeCallbackQueryData, rejectPrefix, bot.MatchTypePrefix, h.reject)
	return b, nil
}

// onlyOwner drops every update not sent by the owner, without replying.
func (h *handlers) onlyOwner(next bot.HandlerFunc) bot.HandlerFunc {
	return func(ctx context.Context, b *bot.Bot, u *models.Update) {
		var from int64
		switch {
		case u.Message != nil && u.Message.From != nil:
			from = u.Message.From.ID
		case u.CallbackQuery != nil:
			from = u.CallbackQuery.From.ID
		}
		if from != h.owner {
			slog.Warn("ignored update from another user", "user_id", from)
			return
		}
		next(ctx, b, u)
	}
}

func (h *handlers) generate(ctx context.Context, b *bot.Bot, u *models.Update) {
	chatID := u.Message.Chat.ID
	day := time.Now().Format(time.DateOnly)
	start := time.Now()
	slog.Info("generate requested", "day", day)
	if err := h.generatePosts(ctx, b, chatID, day); err != nil {
		slog.Error("generate failed", "day", day, "took", time.Since(start), "err", err)
		h.reply(ctx, b, chatID, "❌ "+err.Error())
		return
	}
	slog.Info("generate finished", "day", day, "took", time.Since(start))
}

func (h *handlers) generatePosts(ctx context.Context, b *bot.Bot, chatID int64, day string) error {
	done, err := h.store.HasPostsFor(ctx, day)
	if err != nil {
		return err
	}
	if done {
		slog.Info("posts already generated", "day", day)
		h.reply(ctx, b, chatID, "Today's posts were already generated.")
		return nil
	}
	cats, err := h.store.Categories(ctx)
	if err != nil {
		return err
	}
	drafts, err := h.writer.Write(ctx, cats)
	if err != nil {
		return err
	}
	posts, err := h.store.AddPosts(ctx, day, drafts)
	if errors.Is(err, store.ErrAlreadyGenerated) {
		slog.Info("posts already generated", "day", day)
		h.reply(ctx, b, chatID, "Today's posts were already generated.")
		return nil
	}
	if err != nil {
		return err
	}

	ids := make([]int64, len(posts))
	for i, p := range posts {
		ids[i] = p.ID
	}
	slog.Info("posts saved", "day", day, "post_ids", ids)

	names := make(map[int64]string, len(cats))
	for _, c := range cats {
		names[c.ID] = c.Name
	}
	// ponytail: if a send fails, that post stays pending with no buttons; add a
	// "resend pending" command if Telegram sends ever fail in practice.
	for _, p := range posts {
		id := strconv.FormatInt(p.ID, 10)
		_, err := b.SendMessage(ctx, &bot.SendMessageParams{
			ChatID: chatID,
			Text:   names[p.CategoryID] + "\n\n" + p.Text,
			ReplyMarkup: &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{
				{Text: "✅ Approve", CallbackData: approvePrefix + id},
				{Text: "❌ Reject", CallbackData: rejectPrefix + id},
			}}},
		})
		if err != nil {
			slog.Error("send post failed", "post_id", p.ID, "err", err)
		}
	}
	return nil
}

func (h *handlers) report(ctx context.Context, b *bot.Bot, u *models.Update) {
	slog.Info("report requested")
	text, err := h.buildReport(ctx, time.Now())
	if err != nil {
		slog.Error("report failed", "err", err)
		text = "❌ " + err.Error()
	}
	h.reply(ctx, b, u.Message.Chat.ID, text)
}

// buildReport lists the engagement of each post published in the last
// reportDays days, up to and including now's day, followed by the totals.
func (h *handlers) buildReport(ctx context.Context, now time.Time) (string, error) {
	since := now.AddDate(0, 0, 1-reportDays).Format(time.DateOnly)
	posts, err := h.store.PostedSince(ctx, since)
	if err != nil {
		return "", err
	}
	if len(posts) == 0 {
		return fmt.Sprintf("No posts published in the last %d days.", reportDays), nil
	}
	uris := make([]string, len(posts))
	for i, p := range posts {
		uris[i] = p.URI
	}
	stats, err := h.pub.Engagement(ctx, uris)
	if err != nil {
		return "", err
	}
	cats, err := h.store.Categories(ctx)
	if err != nil {
		return "", err
	}
	names := make(map[int64]string, len(cats))
	for _, c := range cats {
		names[c.ID] = c.Name
	}

	var sb strings.Builder
	var total bluesky.Engagement
	fmt.Fprintf(&sb, "📊 Last %d days: %d posts\n❤️ likes · 🔁 reposts · 💬 replies · 🗨️ quotes\n", reportDays, len(posts))
	for _, p := range posts {
		fmt.Fprintf(&sb, "\n%s · %s\n%s\n", p.Day, names[p.CategoryID], truncate(p.Text, 60))
		e, ok := stats[p.URI]
		if !ok {
			sb.WriteString("deleted on Bluesky\n")
			continue
		}
		sb.WriteString(counts(e))
		sb.WriteString("\n")
		total.Likes += e.Likes
		total.Reposts += e.Reposts
		total.Replies += e.Replies
		total.Quotes += e.Quotes
	}
	sb.WriteString("\nTotal: ")
	sb.WriteString(counts(total))
	return sb.String(), nil
}

func counts(e bluesky.Engagement) string {
	return fmt.Sprintf("❤️ %d · 🔁 %d · 💬 %d · 🗨️ %d", e.Likes, e.Reposts, e.Replies, e.Quotes)
}

func (h *handlers) approve(ctx context.Context, b *bot.Bot, u *models.Update) {
	h.answer(ctx, b, u.CallbackQuery, approvePrefix, func(id int64) (string, error) {
		p, err := h.store.Claim(ctx, id)
		if err != nil {
			return "", err
		}
		uri, err := h.pub.Publish(ctx, p.Text)
		if err != nil {
			if rerr := h.store.Release(ctx, id); rerr != nil {
				slog.Error("release post failed", "post_id", id, "err", rerr)
			}
			return "", fmt.Errorf("publish failed, tap Approve to retry: %w", err)
		}
		if err := h.store.MarkPosted(ctx, id, uri); err != nil {
			return "", fmt.Errorf("posted to Bluesky but not saved: %w", err)
		}
		slog.Info("post published", "post_id", id, "uri", uri)
		return "Posted ✅", nil
	})
}

func (h *handlers) reject(ctx context.Context, b *bot.Bot, u *models.Update) {
	h.answer(ctx, b, u.CallbackQuery, rejectPrefix, func(id int64) (string, error) {
		if err := h.store.Reject(ctx, id); err != nil {
			return "", err
		}
		return "Rejected", nil
	})
}

// answer parses the post ID from the button, runs act, and shows the result:
// a short notice on success, an alert on failure.
func (h *handlers) answer(ctx context.Context, b *bot.Bot, q *models.CallbackQuery, prefix string, act func(id int64) (string, error)) {
	var text string
	id, err := strconv.ParseInt(strings.TrimPrefix(q.Data, prefix), 10, 64)
	if err != nil { // callback data comes from the client, so validate it
		err = errors.New("invalid button data")
	} else {
		text, err = act(id)
	}
	action := strings.TrimSuffix(prefix, ":")
	switch {
	case errors.Is(err, store.ErrNotPending):
		text = "Already handled"
		slog.Info("button ignored, post already handled", "action", action, "data", q.Data)
	case err != nil:
		text = "❌ " + err.Error()
		slog.Error("button failed", "action", action, "data", q.Data, "err", err)
	default:
		slog.Info("button handled", "action", action, "data", q.Data, "result", text)
	}
	_, aerr := b.AnswerCallbackQuery(ctx, &bot.AnswerCallbackQueryParams{
		CallbackQueryID: q.ID,
		Text:            truncate(text, maxAnswerRunes),
		ShowAlert:       err != nil,
	})
	if aerr != nil {
		slog.Error("answer callback failed", "err", aerr)
	}
}

func (h *handlers) reply(ctx context.Context, b *bot.Bot, chatID int64, text string) {
	if _, err := b.SendMessage(ctx, &bot.SendMessageParams{ChatID: chatID, Text: text}); err != nil {
		slog.Error("send message failed", "err", err)
	}
}

// truncate shortens s to at most max runes, ending with "…" when cut.
func truncate(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max-1]) + "…"
}
