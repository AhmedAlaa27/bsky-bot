// Package writer asks the LLM for one post per category and validates the result.
package writer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/firebase/genkit/go/ai"
	"github.com/firebase/genkit/go/genkit"
	"github.com/firebase/genkit/go/plugins/middleware"

	"github.com/AhmedAlaa27/bsky-bot/internal/store"
)

// MaxRunes caps post length. Bluesky allows 300 graphemes; a grapheme is one
// or more runes, so counting runes is never looser than Bluesky's limit.
// ponytail: rejects some emoji-heavy posts that would fit; count graphemes if that matters.
const MaxRunes = 300

// ErrInvalidOutput means the model replied, but not with one valid post per category.
var ErrInvalidOutput = errors.New("invalid model output")

const systemPrompt = `You write posts for a software developer's Bluesky account.
Write exactly one post for each category you are given.
Each post shares one concrete, accurate and useful idea: a tip, a pitfall, or an insight.
Write plain text in a friendly, direct voice, at most 280 characters.
Copy each category name exactly as given into the "category" field.`

type draft struct {
	Category string `json:"category"`
	Text     string `json:"text"`
}

type batch struct {
	Posts []draft `json:"posts"`
}

// Writer generates posts with the Genkit default model.
type Writer struct {
	g     *genkit.Genkit
	retry *middleware.Retry
}

// New returns a Writer that uses g's default model.
// Transient model errors (e.g. 503 high demand) are retried up to 3 times
// with exponential backoff and jitter; errors like 400 are not retried.
func New(g *genkit.Genkit) *Writer {
	return &Writer{g: g, retry: &middleware.Retry{}}
}

// Write generates one post per category in a single model call.
// Returned posts carry CategoryID and Text only.
func (w *Writer) Write(ctx context.Context, cats []store.Category) ([]store.Post, error) {
	out, _, err := genkit.GenerateData[batch](ctx, w.g,
		ai.WithSystem(systemPrompt),
		ai.WithPrompt(userPrompt(cats)),
		ai.WithUse(w.retry),
	)
	if err != nil {
		return nil, fmt.Errorf("generate posts: %w", err)
	}
	return validate(out.Posts, cats)
}

func userPrompt(cats []store.Category) string {
	var b strings.Builder
	b.WriteString("Categories:\n")
	for _, c := range cats {
		b.WriteString("- ")
		b.WriteString(c.Name)
		b.WriteString("\n")
	}
	return b.String()
}

// validate checks there is exactly one non-empty, short-enough post per category.
func validate(drafts []draft, cats []store.Category) ([]store.Post, error) {
	if len(drafts) != len(cats) {
		return nil, fmt.Errorf("%w: got %d posts, want %d", ErrInvalidOutput, len(drafts), len(cats))
	}
	ids := make(map[string]int64, len(cats))
	for _, c := range cats {
		ids[c.Name] = c.ID
	}
	posts := make([]store.Post, 0, len(drafts))
	for _, d := range drafts {
		id, ok := ids[d.Category]
		if !ok {
			return nil, fmt.Errorf("%w: unknown or repeated category %q", ErrInvalidOutput, d.Category)
		}
		delete(ids, d.Category) // a second post for this category now fails the lookup
		text := strings.TrimSpace(d.Text)
		if text == "" {
			return nil, fmt.Errorf("%w: empty post for %q", ErrInvalidOutput, d.Category)
		}
		if n := utf8.RuneCountInString(text); n > MaxRunes {
			return nil, fmt.Errorf("%w: post for %q has %d characters, max %d", ErrInvalidOutput, d.Category, n, MaxRunes)
		}
		posts = append(posts, store.Post{CategoryID: id, Text: text})
	}
	return posts, nil
}
