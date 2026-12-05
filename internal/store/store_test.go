package store

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	return newStoreAt(t, filepath.Join(t.TempDir(), "test.db"))
}

// seedPost adds one pending post for the first category and returns its ID.
func seedPost(t *testing.T, s *Store) int64 {
	t.Helper()
	posts, err := s.AddPosts(context.Background(), "2026-12-04", []Post{{CategoryID: 1, Text: "hello"}})
	if err != nil {
		t.Fatalf("AddPosts: %v", err)
	}
	return posts[0].ID
}

func statusOf(t *testing.T, s *Store, id int64) (Status, string) {
	t.Helper()
	var st Status
	var uri string
	err := s.db.QueryRow(`SELECT status, COALESCE(bsky_uri, '') FROM posts WHERE id = ?`, id).Scan(&st, &uri)
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	return st, uri
}

func countPosts(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM posts`).Scan(&n); err != nil {
		t.Fatalf("count posts: %v", err)
	}
	return n
}

func TestOpenSeedsCategoriesOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	for range 2 { // second Open must not duplicate the seed
		s, err := Open(context.Background(), path)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		s.Close()
	}
	s := newStoreAt(t, path)
	cats, err := s.Categories(context.Background())
	if err != nil {
		t.Fatalf("Categories: %v", err)
	}
	want := []string{"Go", "Web development", "AI-assisted development"}
	if len(cats) != len(want) {
		t.Fatalf("got %d categories, want %d", len(cats), len(want))
	}
	for i, c := range cats {
		if c.Name != want[i] {
			t.Errorf("category %d = %q, want %q", i, c.Name, want[i])
		}
	}
}

func newStoreAt(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestOpenInvalidPath(t *testing.T) {
	if _, err := Open(context.Background(), filepath.Join(t.TempDir(), "missing", "test.db")); err == nil {
		t.Fatal("Open with missing directory: want error, got nil")
	}
}

func TestAddPosts(t *testing.T) {
	tests := []struct {
		name    string
		posts   []Post
		wantErr error // nil means success; errAny means any error
	}{
		{"three categories", []Post{{CategoryID: 1, Text: "a"}, {CategoryID: 2, Text: "b"}, {CategoryID: 3, Text: "c"}}, nil},
		{"duplicate category in batch", []Post{{CategoryID: 1, Text: "a"}, {CategoryID: 1, Text: "b"}}, ErrAlreadyGenerated},
		{"unknown category", []Post{{CategoryID: 1, Text: "a"}, {CategoryID: 99, Text: "b"}}, errAny},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newStore(t)
			got, err := s.AddPosts(context.Background(), "2026-12-04", tt.posts)
			if tt.wantErr != nil {
				if err == nil || (tt.wantErr != errAny && !errors.Is(err, tt.wantErr)) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				if n := countPosts(t, s); n != 0 {
					t.Fatalf("failed batch left %d posts, want 0 (rollback)", n)
				}
				return
			}
			if err != nil {
				t.Fatalf("AddPosts: %v", err)
			}
			for i, p := range got {
				if p.ID == 0 || p.Status != Pending || p.Day != "2026-12-04" || p.Text != tt.posts[i].Text {
					t.Errorf("post %d = %+v", i, p)
				}
			}
		})
	}
}

var errAny = errors.New("any error")

func TestAddPostsSecondTimeSameDay(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	batch := []Post{{CategoryID: 1, Text: "a"}}
	if _, err := s.AddPosts(ctx, "2026-12-04", batch); err != nil {
		t.Fatalf("first AddPosts: %v", err)
	}
	if _, err := s.AddPosts(ctx, "2026-12-04", batch); !errors.Is(err, ErrAlreadyGenerated) {
		t.Fatalf("same day: err = %v, want ErrAlreadyGenerated", err)
	}
	if _, err := s.AddPosts(ctx, "2026-12-05", batch); err != nil {
		t.Fatalf("next day: %v", err)
	}
}

func TestPostedSince(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	// Day 03: posted (cat 1) + rejected (cat 2). Day 04: posted (cat 2) + pending (cat 1).
	for day, cats := range map[string][]int64{"2026-12-03": {1, 2}, "2026-12-04": {2, 1}} {
		posts, err := s.AddPosts(ctx, day, []Post{{CategoryID: cats[0], Text: "posted"}, {CategoryID: cats[1], Text: "other"}})
		if err != nil {
			t.Fatalf("AddPosts: %v", err)
		}
		if _, err := s.Claim(ctx, posts[0].ID); err != nil {
			t.Fatalf("Claim: %v", err)
		}
		if err := s.MarkPosted(ctx, posts[0].ID, "at://"+day); err != nil {
			t.Fatalf("MarkPosted: %v", err)
		}
		if day == "2026-12-03" {
			if err := s.Reject(ctx, posts[1].ID); err != nil {
				t.Fatalf("Reject: %v", err)
			}
		}
	}

	tests := []struct {
		since string
		want  []string // URIs in order
	}{
		{"2026-12-01", []string{"at://2026-12-03", "at://2026-12-04"}},
		{"2026-12-04", []string{"at://2026-12-04"}},
		{"2026-12-05", nil},
	}
	for _, tt := range tests {
		t.Run(tt.since, func(t *testing.T) {
			posts, err := s.PostedSince(ctx, tt.since)
			if err != nil {
				t.Fatalf("PostedSince: %v", err)
			}
			var got []string
			for _, p := range posts {
				if p.Status != Posted || p.Text != "posted" {
					t.Errorf("post = %+v, want a posted one", p)
				}
				got = append(got, p.URI)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("got %v, want %v", got, tt.want)
				}
			}
		})
	}
}

func TestHasPostsFor(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	seedPost(t, s)
	tests := []struct {
		day  string
		want bool
	}{
		{"2026-12-04", true},
		{"2026-12-05", false},
	}
	for _, tt := range tests {
		t.Run(tt.day, func(t *testing.T) {
			got, err := s.HasPostsFor(ctx, tt.day)
			if err != nil {
				t.Fatalf("HasPostsFor: %v", err)
			}
			if got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestTransitions(t *testing.T) {
	ctx := context.Background()
	claim := func(s *Store, id int64) error { _, err := s.Claim(ctx, id); return err }
	release := func(s *Store, id int64) error { return s.Release(ctx, id) }
	reject := func(s *Store, id int64) error { return s.Reject(ctx, id) }
	posted := func(s *Store, id int64) error { return s.MarkPosted(ctx, id, "at://uri") }

	tests := []struct {
		name    string
		steps   []func(*Store, int64) error // all but the last must succeed
		wantErr error
		want    Status
		wantURI string
	}{
		{"claim pending", []func(*Store, int64) error{claim}, nil, Publishing, ""},
		{"claim twice", []func(*Store, int64) error{claim, claim}, ErrNotPending, Publishing, ""},
		{"claim rejected", []func(*Store, int64) error{reject, claim}, ErrNotPending, Rejected, ""},
		{"mark posted", []func(*Store, int64) error{claim, posted}, nil, Posted, "at://uri"},
		{"mark posted without claim", []func(*Store, int64) error{posted}, ErrNotPending, Pending, ""},
		{"release", []func(*Store, int64) error{claim, release}, nil, Pending, ""},
		{"release then claim again", []func(*Store, int64) error{claim, release, claim}, nil, Publishing, ""},
		{"release pending", []func(*Store, int64) error{release}, ErrNotPending, Pending, ""},
		{"reject pending", []func(*Store, int64) error{reject}, nil, Rejected, ""},
		{"reject twice", []func(*Store, int64) error{reject, reject}, ErrNotPending, Rejected, ""},
		{"reject while publishing", []func(*Store, int64) error{claim, reject}, ErrNotPending, Publishing, ""},
		{"reject posted", []func(*Store, int64) error{claim, posted, reject}, ErrNotPending, Posted, "at://uri"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newStore(t)
			id := seedPost(t, s)
			var err error
			for i, step := range tt.steps {
				err = step(s, id)
				if i < len(tt.steps)-1 && err != nil {
					t.Fatalf("step %d: %v", i, err)
				}
			}
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if st, uri := statusOf(t, s, id); st != tt.want || uri != tt.wantURI {
				t.Errorf("status = %q uri = %q, want %q %q", st, uri, tt.want, tt.wantURI)
			}
		})
	}
}

func TestClaimReturnsPost(t *testing.T) {
	s := newStore(t)
	id := seedPost(t, s)
	p, err := s.Claim(context.Background(), id)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if p.ID != id || p.Text != "hello" || p.Status != Publishing {
		t.Errorf("Claim = %+v", p)
	}
}

func TestUnknownPostID(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if _, err := s.Claim(ctx, 42); !errors.Is(err, ErrNotPending) {
		t.Errorf("Claim: err = %v, want ErrNotPending", err)
	}
	if err := s.Reject(ctx, 42); !errors.Is(err, ErrNotPending) {
		t.Errorf("Reject: err = %v, want ErrNotPending", err)
	}
}

// Two taps on Approve run concurrently; exactly one may win (F6).
func TestClaimConcurrent(t *testing.T) {
	s := newStore(t)
	id := seedPost(t, s)
	const n = 10
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for range n {
		wg.Go(func() {
			_, err := s.Claim(context.Background(), id)
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	won := 0
	for err := range errs {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, ErrNotPending):
			t.Errorf("unexpected error: %v", err)
		}
	}
	if won != 1 {
		t.Fatalf("%d claims succeeded, want 1", won)
	}
}

func TestClosedStore(t *testing.T) {
	s := newStore(t)
	s.Close()
	ctx := context.Background()
	if _, err := s.Categories(ctx); err == nil {
		t.Error("Categories on closed store: want error")
	}
	if _, err := s.HasPostsFor(ctx, "2026-12-04"); err == nil {
		t.Error("HasPostsFor on closed store: want error")
	}
	if _, err := s.PostedSince(ctx, "2026-12-04"); err == nil {
		t.Error("PostedSince on closed store: want error")
	}
	if _, err := s.AddPosts(ctx, "2026-12-04", []Post{{CategoryID: 1, Text: "a"}}); err == nil {
		t.Error("AddPosts on closed store: want error")
	}
	if _, err := s.Claim(ctx, 1); err == nil || errors.Is(err, ErrNotPending) {
		t.Errorf("Claim on closed store: err = %v, want a database error", err)
	}
	if err := s.Reject(ctx, 1); err == nil || errors.Is(err, ErrNotPending) {
		t.Errorf("Reject on closed store: err = %v, want a database error", err)
	}
}
