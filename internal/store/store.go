// Package store keeps categories and posts in SQLite.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Status is the lifecycle state of a post.
type Status string

const (
	Pending    Status = "pending"
	Publishing Status = "publishing"
	Posted     Status = "posted"
	Rejected   Status = "rejected"
)

var (
	// ErrAlreadyGenerated means posts already exist for that day and category.
	ErrAlreadyGenerated = errors.New("posts already generated for this day")
	// ErrNotPending means the post is missing or not in the state the change needs.
	ErrNotPending = errors.New("post is not in the expected state")
)

// Category is a topic the bot posts about.
type Category struct {
	ID   int64
	Name string
}

// Post is one generated Bluesky post.
type Post struct {
	ID         int64
	CategoryID int64
	Day        string // YYYY-MM-DD
	Text       string
	Status     Status
	URI        string // at:// URI, set once posted
}

// Store wraps the SQLite database. It is safe for concurrent use.
type Store struct {
	db *sql.DB
}

// ponytail: no migration tool; add one when the schema first changes.
const schema = `
CREATE TABLE IF NOT EXISTS categories (
	id   INTEGER PRIMARY KEY,
	name TEXT NOT NULL UNIQUE
);
CREATE TABLE IF NOT EXISTS posts (
	id          INTEGER PRIMARY KEY,
	category_id INTEGER NOT NULL REFERENCES categories(id),
	day         TEXT NOT NULL,
	text        TEXT NOT NULL,
	status      TEXT NOT NULL DEFAULT 'pending'
	            CHECK (status IN ('pending', 'publishing', 'posted', 'rejected')),
	bsky_uri    TEXT,
	UNIQUE (category_id, day)
);
INSERT OR IGNORE INTO categories (id, name) VALUES
	(1, 'Go'),
	(2, 'Web development'),
	(3, 'AI-assisted development');
`

// Open opens (or creates) the database at path and applies the schema.
func Open(ctx context.Context, path string) (*Store, error) {
	// Pragmas go in the DSN so every pooled connection gets them.
	// _txlock=immediate makes write transactions take the lock up front.
	dsn := "file:" + path +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	if _, err := db.ExecContext(ctx, schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	return &Store{db: db}, nil
}

// Close closes the database.
func (s *Store) Close() error {
	return s.db.Close()
}

// Categories returns all categories ordered by ID.
func (s *Store) Categories(ctx context.Context) ([]Category, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name FROM categories ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("query categories: %w", err)
	}
	defer rows.Close()

	var cats []Category
	for rows.Next() {
		var c Category
		if err := rows.Scan(&c.ID, &c.Name); err != nil {
			return nil, fmt.Errorf("scan category: %w", err)
		}
		cats = append(cats, c)
	}
	return cats, rows.Err()
}

// HasPostsFor reports whether any posts exist for day.
func (s *Store) HasPostsFor(ctx context.Context, day string) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM posts WHERE day = ?)`, day).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check posts for %s: %w", day, err)
	}
	return exists, nil
}

// PostedSince returns the posted posts from day (YYYY-MM-DD) onward, oldest first.
func (s *Store) PostedSince(ctx context.Context, day string) ([]Post, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, category_id, day, text, status, bsky_uri FROM posts
		 WHERE status = 'posted' AND day >= ? ORDER BY day, category_id`, day)
	if err != nil {
		return nil, fmt.Errorf("query posted posts: %w", err)
	}
	defer rows.Close()

	var posts []Post
	for rows.Next() {
		var p Post
		if err := rows.Scan(&p.ID, &p.CategoryID, &p.Day, &p.Text, &p.Status, &p.URI); err != nil {
			return nil, fmt.Errorf("scan post: %w", err)
		}
		posts = append(posts, p)
	}
	return posts, rows.Err()
}

// AddPosts saves posts for day as pending, all or nothing.
// Only CategoryID and Text of each input post are used.
func (s *Store) AddPosts(ctx context.Context, day string, posts []Post) ([]Post, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() // no-op after Commit

	saved := make([]Post, 0, len(posts))
	for _, p := range posts {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO posts (category_id, day, text) VALUES (?, ?, ?)`, p.CategoryID, day, p.Text)
		if err != nil {
			if isUniqueViolation(err) {
				return nil, ErrAlreadyGenerated
			}
			return nil, fmt.Errorf("insert post: %w", err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return nil, fmt.Errorf("post id: %w", err)
		}
		saved = append(saved, Post{ID: id, CategoryID: p.CategoryID, Day: day, Text: p.Text, Status: Pending})
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	return saved, nil
}

// Claim moves a pending post to publishing and returns it.
// Only one concurrent caller can claim a post; the rest get ErrNotPending.
func (s *Store) Claim(ctx context.Context, id int64) (Post, error) {
	p := Post{ID: id, Status: Publishing}
	err := s.db.QueryRowContext(ctx,
		`UPDATE posts SET status = 'publishing' WHERE id = ? AND status = 'pending'
		 RETURNING category_id, day, text`, id).Scan(&p.CategoryID, &p.Day, &p.Text)
	if errors.Is(err, sql.ErrNoRows) {
		return Post{}, ErrNotPending
	}
	if err != nil {
		return Post{}, fmt.Errorf("claim post %d: %w", id, err)
	}
	return p, nil
}

// MarkPosted records a successful publish of a claimed post.
// ponytail: a crash between Claim and MarkPosted leaves the post in 'publishing';
// fix it by hand in SQLite, add a startup reset if it ever happens.
func (s *Store) MarkPosted(ctx context.Context, id int64, uri string) error {
	return s.exec(ctx, `UPDATE posts SET status = 'posted', bsky_uri = ? WHERE id = ? AND status = 'publishing'`, uri, id)
}

// Release returns a claimed post to pending after a failed publish.
func (s *Store) Release(ctx context.Context, id int64) error {
	return s.exec(ctx, `UPDATE posts SET status = 'pending' WHERE id = ? AND status = 'publishing'`, id)
}

// Reject marks a pending post as rejected.
func (s *Store) Reject(ctx context.Context, id int64) error {
	return s.exec(ctx, `UPDATE posts SET status = 'rejected' WHERE id = ? AND status = 'pending'`, id)
}

// exec runs a status change and returns ErrNotPending if no row matched.
func (s *Store) exec(ctx context.Context, query string, args ...any) error {
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("update post: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected: %w", err)
	}
	if n == 0 {
		return ErrNotPending
	}
	return nil
}

func isUniqueViolation(err error) bool {
	var se *sqlite.Error
	return errors.As(err, &se) && se.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE
}
