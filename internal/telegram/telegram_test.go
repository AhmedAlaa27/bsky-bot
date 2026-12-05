package telegram

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/goleak"

	"github.com/AhmedAlaa27/bsky-bot/internal/bluesky"
	"github.com/AhmedAlaa27/bsky-bot/internal/store"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

const (
	owner    = int64(1001)
	stranger = int64(2002)
)

// call is one Bot API request received by the fake Telegram server.
type call struct {
	method string
	form   map[string]string
}

// fakeTelegram records Bot API calls. sendMessage fails when failSend is set.
type fakeTelegram struct {
	mu       sync.Mutex
	calls    []call
	failSend bool
}

func (f *fakeTelegram) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r.ParseMultipartForm(1 << 20)
	c := call{method: r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:], form: map[string]string{}}
	for k, v := range r.Form {
		c.form[k] = v[0]
	}
	f.mu.Lock()
	f.calls = append(f.calls, c)
	fail := f.failSend && c.method == "sendMessage"
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	switch {
	case fail:
		w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`))
	case c.method == "sendMessage":
		w.Write([]byte(`{"ok":true,"result":{"message_id":1,"date":0,"chat":{"id":1001,"type":"private"}}}`))
	default:
		w.Write([]byte(`{"ok":true,"result":true}`))
	}
}

func (f *fakeTelegram) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeTelegram) byMethod(method string) []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []call
	for _, c := range f.calls {
		if c.method == method {
			out = append(out, c)
		}
	}
	return out
}

type fakeWriter struct {
	err   error
	calls int
}

func (f *fakeWriter) Write(_ context.Context, cats []store.Category) ([]store.Post, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	posts := make([]store.Post, len(cats))
	for i, c := range cats {
		posts[i] = store.Post{CategoryID: c.ID, Text: "post about " + c.Name}
	}
	return posts, nil
}

type fakePublisher struct {
	err   error
	texts []string
	stats map[string]bluesky.Engagement // returned by Engagement; URIs not in it count as deleted
}

func (f *fakePublisher) Engagement(_ context.Context, uris []string) (map[string]bluesky.Engagement, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := map[string]bluesky.Engagement{}
	for _, u := range uris {
		if e, ok := f.stats[u]; ok {
			out[u] = e
		}
	}
	return out, nil
}

func (f *fakePublisher) Publish(_ context.Context, text string) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	f.texts = append(f.texts, text)
	return "at://did:plc:abc/app.bsky.feed.post/" + strconv.Itoa(len(f.texts)), nil
}

type env struct {
	bot   *bot.Bot
	tg    *fakeTelegram
	store *store.Store
	w     *fakeWriter
	pub   *fakePublisher
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{tg: &fakeTelegram{}, w: &fakeWriter{}, pub: &fakePublisher{}}
	srv := httptest.NewServer(e.tg)
	t.Cleanup(srv.Close)

	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	e.store = s

	e.bot, err = New("token", owner, s, e.w, e.pub,
		bot.WithServerURL(srv.URL), bot.WithSkipGetMe(), bot.WithNotAsyncHandlers())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return e
}

func (e *env) send(from int64, text string) {
	e.bot.ProcessUpdate(context.Background(), &models.Update{Message: &models.Message{
		From:     &models.User{ID: from},
		Chat:     models.Chat{ID: from, Type: models.ChatTypePrivate},
		Text:     text,
		Entities: []models.MessageEntity{{Type: models.MessageEntityTypeBotCommand, Offset: 0, Length: len(text)}},
	}})
}

func (e *env) tap(from int64, data string) {
	e.bot.ProcessUpdate(context.Background(), &models.Update{CallbackQuery: &models.CallbackQuery{
		ID:   "cb-" + data,
		From: models.User{ID: from},
		Data: data,
	}})
}

// lastAnswer returns the text and alert flag of the last answerCallbackQuery.
func (e *env) lastAnswer(t *testing.T) (string, bool) {
	t.Helper()
	answers := e.tg.byMethod("answerCallbackQuery")
	if len(answers) == 0 {
		t.Fatal("no answerCallbackQuery call")
	}
	a := answers[len(answers)-1]
	return a.form["text"], a.form["show_alert"] == "true"
}

func (e *env) status(t *testing.T, id int64) store.Status {
	t.Helper()
	_, err := e.store.Claim(context.Background(), id)
	switch {
	case err == nil:
		e.store.Release(context.Background(), id) // put it back
		return store.Pending
	case errors.Is(err, store.ErrNotPending):
		return "not pending"
	}
	t.Fatalf("Claim: %v", err)
	return ""
}

func TestGenerate(t *testing.T) {
	e := newEnv(t)
	e.send(owner, "/generate")

	msgs := e.tg.byMethod("sendMessage")
	if len(msgs) != 3 {
		t.Fatalf("got %d messages, want 3", len(msgs))
	}
	for i, m := range msgs {
		id := strconv.Itoa(i + 1)
		if m.form["chat_id"] != strconv.FormatInt(owner, 10) {
			t.Errorf("message %d chat_id = %q", i, m.form["chat_id"])
		}
		if !strings.Contains(m.form["text"], "post about ") {
			t.Errorf("message %d text = %q", i, m.form["text"])
		}
		kb := m.form["reply_markup"]
		if !strings.Contains(kb, `"approve:`+id+`"`) || !strings.Contains(kb, `"reject:`+id+`"`) {
			t.Errorf("message %d keyboard = %s", i, kb)
		}
	}
	if done, _ := e.store.HasPostsFor(context.Background(), time.Now().Format(time.DateOnly)); !done {
		t.Error("posts not saved for today")
	}
}

func TestGenerateTwiceSameDay(t *testing.T) {
	e := newEnv(t)
	e.send(owner, "/generate")
	e.send(owner, "/generate")

	if e.w.calls != 1 {
		t.Errorf("writer called %d times, want 1", e.w.calls)
	}
	msgs := e.tg.byMethod("sendMessage")
	if got := msgs[len(msgs)-1].form["text"]; !strings.Contains(got, "already generated") {
		t.Errorf("reply = %q, want already-generated notice", got)
	}
}

func TestGenerateWriterError(t *testing.T) {
	e := newEnv(t)
	e.w.err = errors.New("quota exceeded")
	e.send(owner, "/generate")

	msgs := e.tg.byMethod("sendMessage")
	if len(msgs) != 1 || !strings.Contains(msgs[0].form["text"], "quota exceeded") {
		t.Fatalf("messages = %+v, want one error reply", msgs)
	}
	if done, _ := e.store.HasPostsFor(context.Background(), time.Now().Format(time.DateOnly)); done {
		t.Error("posts saved despite writer error")
	}

	e.w.err = nil // retry works (F7)
	e.send(owner, "/generate")
	if n := len(e.tg.byMethod("sendMessage")); n != 4 {
		t.Errorf("after retry: %d messages, want 4", n)
	}
}

func TestGenerateStoreError(t *testing.T) {
	e := newEnv(t)
	e.store.Close()
	e.send(owner, "/generate")
	msgs := e.tg.byMethod("sendMessage")
	if len(msgs) != 1 || !strings.Contains(msgs[0].form["text"], "❌") {
		t.Fatalf("messages = %+v, want one error reply", msgs)
	}
}

func TestGenerateSendError(t *testing.T) {
	e := newEnv(t)
	e.tg.failSend = true
	e.send(owner, "/generate") // must not panic; posts stay saved
	if done, _ := e.store.HasPostsFor(context.Background(), time.Now().Format(time.DateOnly)); !done {
		t.Error("posts not saved")
	}
}

func TestStrangerIgnored(t *testing.T) {
	e := newEnv(t)
	e.send(owner, "/generate")
	before := e.tg.count()

	e.send(stranger, "/generate")
	e.tap(stranger, "approve:1")
	e.tap(stranger, "reject:1")

	if e.w.calls != 1 {
		t.Errorf("writer called %d times, want 1", e.w.calls)
	}
	if len(e.pub.texts) != 0 {
		t.Errorf("published %v for a stranger", e.pub.texts)
	}
	if after := e.tg.count(); after != before {
		t.Errorf("bot replied to a stranger: %d calls, want %d", after, before)
	}
	if got := e.status(t, 1); got != store.Pending {
		t.Errorf("post 1 status = %q, want pending", got)
	}
}

func TestOtherUpdatesIgnored(t *testing.T) {
	e := newEnv(t)
	e.send(owner, "/start")
	e.bot.ProcessUpdate(context.Background(), &models.Update{}) // no message, no callback
	if n := e.tg.count(); n != 0 {
		t.Errorf("got %d Bot API calls, want 0", n)
	}
}

func TestApprove(t *testing.T) {
	tests := []struct {
		name      string
		taps      []string
		pubErr    error
		wantText  string
		wantAlert bool
		wantPosts int
		wantState store.Status
	}{
		{"approve", []string{"approve:1"}, nil, "Posted", false, 1, "not pending"},
		{"approve twice", []string{"approve:1", "approve:1"}, nil, "Already handled", true, 1, "not pending"},
		{"publish fails", []string{"approve:1"}, errors.New("bluesky down"), "bluesky down", true, 0, store.Pending},
		{"reject", []string{"reject:1"}, nil, "Rejected", false, 0, "not pending"},
		{"approve after reject", []string{"reject:1", "approve:1"}, nil, "Already handled", true, 0, "not pending"},
		{"reject after approve", []string{"approve:1", "reject:1"}, nil, "Already handled", true, 1, "not pending"},
		{"bad id", []string{"approve:abc"}, nil, "invalid button data", true, 0, store.Pending},
		{"unknown post", []string{"approve:99"}, nil, "Already handled", true, 0, store.Pending},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.send(owner, "/generate")
			e.pub.err = tt.pubErr
			for _, data := range tt.taps {
				e.tap(owner, data)
			}
			text, alert := e.lastAnswer(t)
			if !strings.Contains(text, tt.wantText) || alert != tt.wantAlert {
				t.Errorf("answer = %q alert=%v, want %q alert=%v", text, alert, tt.wantText, tt.wantAlert)
			}
			if len(e.pub.texts) != tt.wantPosts {
				t.Errorf("published %d posts, want %d", len(e.pub.texts), tt.wantPosts)
			}
			if got := e.status(t, 1); got != tt.wantState {
				t.Errorf("post 1 status = %q, want %q", got, tt.wantState)
			}
		})
	}
}

func TestApproveAfterPublishFailureRetries(t *testing.T) {
	e := newEnv(t)
	e.send(owner, "/generate")
	e.pub.err = errors.New("bluesky down")
	e.tap(owner, "approve:1")
	e.pub.err = nil
	e.tap(owner, "approve:1")
	if text, _ := e.lastAnswer(t); !strings.Contains(text, "Posted") {
		t.Errorf("retry answer = %q, want Posted", text)
	}
	if len(e.pub.texts) != 1 || e.pub.texts[0] != "post about Go" {
		t.Errorf("published %v, want [post about Go]", e.pub.texts)
	}
}

func TestCallbackStoreError(t *testing.T) {
	e := newEnv(t)
	e.send(owner, "/generate")
	e.store.Close()
	for _, data := range []string{"approve:1", "reject:1"} {
		e.tap(owner, data)
		if text, alert := e.lastAnswer(t); !alert || !strings.Contains(text, "❌") {
			t.Errorf("%s: answer = %q alert=%v, want error alert", data, text, alert)
		}
	}
}

func TestTruncate(t *testing.T) {
	tests := []struct {
		in   string
		max  int
		want string
	}{
		{"short", 10, "short"},
		{"exactly", 7, "exactly"},
		{"toolong", 4, "too…"},
		{"ééééé", 3, "éé…"},
	}
	for _, tt := range tests {
		if got := truncate(tt.in, tt.max); got != tt.want {
			t.Errorf("truncate(%q, %d) = %q, want %q", tt.in, tt.max, got, tt.want)
		}
	}
}

// publish saves one post per category for day and marks them posted with
// URIs at://<day>/<category ID>.
func (e *env) publish(t *testing.T, day string) {
	t.Helper()
	ctx := context.Background()
	posts, err := e.store.AddPosts(ctx, day, []store.Post{{CategoryID: 1, Text: "go post"}, {CategoryID: 2, Text: "web post"}})
	if err != nil {
		t.Fatalf("AddPosts: %v", err)
	}
	for _, p := range posts {
		if _, err := e.store.Claim(ctx, p.ID); err != nil {
			t.Fatalf("Claim: %v", err)
		}
		if err := e.store.MarkPosted(ctx, p.ID, "at://"+day+"/"+strconv.FormatInt(p.CategoryID, 10)); err != nil {
			t.Fatalf("MarkPosted: %v", err)
		}
	}
}

func TestReport(t *testing.T) {
	e := newEnv(t)
	today := time.Now().Format(time.DateOnly)
	e.publish(t, today)
	e.pub.stats = map[string]bluesky.Engagement{
		"at://" + today + "/1": {Likes: 4, Reposts: 1, Replies: 2, Quotes: 1},
	} // category 2's post is deleted on Bluesky
	e.send(owner, "/report")

	msgs := e.tg.byMethod("sendMessage")
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	got := msgs[0].form["text"]
	for _, want := range []string{
		"Last 7 days: 2 posts",
		today + " · Go\ngo post\n❤️ 4 · 🔁 1 · 💬 2 · 🗨️ 1",
		today + " · Web development\nweb post\ndeleted on Bluesky",
		"Total: ❤️ 4 · 🔁 1 · 💬 2 · 🗨️ 1",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("report missing %q:\n%s", want, got)
		}
	}
}

func TestReportErrors(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, e *env)
		want  string
	}{
		{"no posts", func(*testing.T, *env) {}, "No posts published in the last 7 days."},
		{"bluesky fails", func(t *testing.T, e *env) {
			e.publish(t, time.Now().Format(time.DateOnly))
			e.pub.err = errors.New("bluesky down")
		}, "❌ bluesky down"},
		{"store fails", func(_ *testing.T, e *env) { e.store.Close() }, "❌ "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			tt.setup(t, e)
			e.send(owner, "/report")
			msgs := e.tg.byMethod("sendMessage")
			if len(msgs) != 1 || !strings.Contains(msgs[0].form["text"], tt.want) {
				t.Fatalf("messages = %+v, want one reply containing %q", msgs, tt.want)
			}
		})
	}
}

func TestBuildReportWindow(t *testing.T) {
	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.Local)
	tests := []struct {
		day  string
		want bool
	}{
		{"2026-12-10", true},  // today
		{"2026-12-04", true},  // 6 days ago: oldest day in the window
		{"2026-12-03", false}, // 7 days ago
	}
	for _, tt := range tests {
		t.Run(tt.day, func(t *testing.T) {
			e := newEnv(t)
			e.publish(t, tt.day)
			h := &handlers{store: e.store, pub: e.pub}
			got, err := h.buildReport(context.Background(), now)
			if err != nil {
				t.Fatalf("buildReport: %v", err)
			}
			if strings.Contains(got, tt.day) != tt.want {
				t.Errorf("report includes %s = %v, want %v:\n%s", tt.day, !tt.want, tt.want, got)
			}
		})
	}
}
