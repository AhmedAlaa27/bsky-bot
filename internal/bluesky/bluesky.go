// Package bluesky logs in with an app password, publishes posts and reads
// their engagement.
package bluesky

import (
	"context"
	"fmt"

	comatproto "github.com/bluesky-social/indigo/api/atproto"
	appbsky "github.com/bluesky-social/indigo/api/bsky"
	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
	lexutil "github.com/bluesky-social/indigo/lex/util"
)

// Client publishes posts to one account. The access token is refreshed
// automatically by atclient when it expires.
type Client struct {
	api *atclient.APIClient
}

// Login resolves handle through dir and logs in with an app password.
// Pass identity.DefaultDirectory() in production.
func Login(ctx context.Context, dir identity.Directory, handle, password string) (*Client, error) {
	id, err := syntax.ParseAtIdentifier(handle)
	if err != nil {
		return nil, fmt.Errorf("parse handle %q: %w", handle, err)
	}
	api, err := atclient.LoginWithPassword(ctx, dir, id, password, "", nil)
	if err != nil {
		return nil, fmt.Errorf("login as %s: %w", handle, err)
	}
	return &Client{api: api}, nil
}

// Publish creates a text post and returns its at:// URI.
// ponytail: plain text only, links and mentions are not clickable; add facets if needed.
func (c *Client) Publish(ctx context.Context, text string) (string, error) {
	out, err := comatproto.RepoCreateRecord(ctx, c.api, &comatproto.RepoCreateRecord_Input{
		Repo:       c.api.AccountDID.String(),
		Collection: "app.bsky.feed.post",
		Record: &lexutil.LexiconTypeDecoder{Val: &appbsky.FeedPost{
			Text:      text,
			CreatedAt: syntax.DatetimeNow().String(),
		}},
	})
	if err != nil {
		return "", fmt.Errorf("create post: %w", err)
	}
	return out.Uri, nil
}

// Engagement counts the interactions on one post.
type Engagement struct {
	Likes, Reposts, Replies, Quotes int64
}

// Engagement returns the counts for each post, keyed by at:// URI.
// Deleted posts are missing from the result.
// ponytail: one request, so at most 25 URIs (the API limit); batch if callers ever need more.
func (c *Client) Engagement(ctx context.Context, uris []string) (map[string]Engagement, error) {
	out, err := appbsky.FeedGetPosts(ctx, c.api, uris)
	if err != nil {
		return nil, fmt.Errorf("get posts: %w", err)
	}
	m := make(map[string]Engagement, len(out.Posts))
	for _, p := range out.Posts {
		m[p.Uri] = Engagement{
			Likes:   deref(p.LikeCount),
			Reposts: deref(p.RepostCount),
			Replies: deref(p.ReplyCount),
			Quotes:  deref(p.QuoteCount),
		}
	}
	return m, nil
}

// deref returns 0 for a count the API left out.
func deref(n *int64) int64 {
	if n == nil {
		return 0
	}
	return *n
}
