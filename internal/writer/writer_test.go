package writer

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/firebase/genkit/go/ai"
	"github.com/firebase/genkit/go/core/status"
	"github.com/firebase/genkit/go/genkit"
	"github.com/firebase/genkit/go/plugins/middleware"
	"go.uber.org/goleak"

	"github.com/AhmedAlaa27/bsky-bot/internal/store"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

var cats = []store.Category{{ID: 1, Name: "Go"}, {ID: 2, Name: "Web development"}, {ID: 3, Name: "AI-assisted development"}}

func mk(cat, text string) draft { return draft{Category: cat, Text: text} }

func TestValidate(t *testing.T) {
	ok := []draft{mk("Go", "a"), mk("Web development", "b"), mk("AI-assisted development", "c")}
	tests := []struct {
		name    string
		drafts  []draft
		wantErr bool
	}{
		{"one per category", ok, false},
		{"text at limit", []draft{mk("Go", strings.Repeat("é", MaxRunes)), ok[1], ok[2]}, false},
		{"text over limit", []draft{mk("Go", strings.Repeat("a", MaxRunes+1)), ok[1], ok[2]}, true},
		{"empty text", []draft{mk("Go", "   "), ok[1], ok[2]}, true},
		{"unknown category", []draft{mk("Rust", "a"), ok[1], ok[2]}, true},
		{"duplicate category", []draft{ok[0], ok[0], ok[2]}, true},
		{"too few", ok[:2], true},
		{"too many", append(ok[:3:3], mk("Go", "d")), true},
		{"none", nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := validate(tt.drafts, cats)
			if tt.wantErr {
				if !errors.Is(err, ErrInvalidOutput) {
					t.Fatalf("err = %v, want ErrInvalidOutput", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("validate: %v", err)
			}
			for i, p := range got {
				if p.CategoryID != cats[i].ID || p.Text != tt.drafts[i].Text {
					t.Errorf("post %d = %+v", i, p)
				}
			}
		})
	}
}

func TestValidateTrimsText(t *testing.T) {
	got, err := validate([]draft{mk("Go", "  hi \n"), mk("Web development", "b"), mk("AI-assisted development", "c")}, cats)
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	if got[0].Text != "hi" {
		t.Errorf("Text = %q, want %q", got[0].Text, "hi")
	}
}

func TestUserPromptListsCategories(t *testing.T) {
	p := userPrompt(cats)
	for _, c := range cats {
		if !strings.Contains(p, "- "+c.Name+"\n") {
			t.Errorf("prompt missing category %q:\n%s", c.Name, p)
		}
	}
}

// newWriter returns a Writer backed by a fake model. Call i fails with errs[i]
// when that is non-nil, otherwise it replies with reply. calls counts model calls.
func newWriter(t *testing.T, reply string, errs ...error) (w *Writer, calls *atomic.Int32) {
	t.Helper()
	// genkit.Init starts a signal-watching goroutine that exits only when this context ends.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	g := genkit.Init(ctx, genkit.WithDefaultModel("test/fake"))
	calls = &atomic.Int32{}
	genkit.DefineModelAction(g, "test/fake", &ai.ModelOptions{Supports: &ai.ModelSupports{SystemRole: true, Multiturn: true}},
		func(_ context.Context, req *ai.ModelRequest, _ map[string]any, _ ai.ModelStreamCallback) (*ai.ModelResponse, error) {
			if i := int(calls.Add(1)) - 1; i < len(errs) && errs[i] != nil {
				return nil, errs[i]
			}
			return &ai.ModelResponse{Request: req, Message: ai.NewModelTextMessage(reply), FinishReason: ai.FinishReasonStop}, nil
		})
	w = New(g)
	w.retry = &middleware.Retry{InitialDelayMs: 1, MaxDelayMs: 1, NoJitter: true} // keep tests fast
	return w, calls
}

const validReply = `{"posts":[
	{"category":"Go","text":"Go tip"},
	{"category":"Web development","text":"Web tip"},
	{"category":"AI-assisted development","text":"AI tip"}]}`

func TestWrite(t *testing.T) {
	busy := status.Errorf(status.ErrUnavailable, "this model is currently experiencing high demand")
	badRequest := status.Errorf(status.ErrInvalidArgument, "bad request")
	tests := []struct {
		name      string
		reply     string
		errs      []error // per model call
		wantErr   error   // nil means success; errAny means any error
		wantCalls int32
	}{
		{"valid JSON", validReply, nil, nil, 1},
		{"JSON in code fence", "```json\n" + validReply + "\n```", nil, nil, 1},
		{"busy then ok is retried", validReply, []error{busy}, nil, 2},
		{"busy on every attempt", validReply, []error{busy, busy, busy, busy}, busy, 4},
		{"bad request is not retried", validReply, []error{badRequest}, badRequest, 1},
		{"not JSON", "Sorry, I can't help with that.", nil, errAny, 1},
		{"invalid posts", `{"posts":[{"category":"Go","text":"only one"}]}`, nil, ErrInvalidOutput, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w, calls := newWriter(t, tt.reply, tt.errs...)
			got, err := w.Write(context.Background(), cats)
			if n := calls.Load(); n != tt.wantCalls {
				t.Errorf("model called %d times, want %d", n, tt.wantCalls)
			}
			if tt.wantErr != nil {
				if err == nil || (tt.wantErr != errAny && !errors.Is(err, tt.wantErr)) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Write: %v", err)
			}
			want := []string{"Go tip", "Web tip", "AI tip"}
			for i, p := range got {
				if p.CategoryID != cats[i].ID || p.Text != want[i] {
					t.Errorf("post %d = %+v", i, p)
				}
			}
		})
	}
}

var errAny = errors.New("any error")
