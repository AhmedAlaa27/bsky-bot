package bluesky

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"go.uber.org/goleak"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

const (
	testHandle   = "bot.test"
	testDID      = "did:plc:abc123"
	testPassword = "app-pass"
	testURI      = "at://did:plc:abc123/app.bsky.feed.post/3k"
	bareURI      = "at://did:plc:abc123/app.bsky.feed.post/3m"
	deletedURI   = "at://did:plc:abc123/app.bsky.feed.post/3x"
)

// createRecordInput is what the fake PDS received on createRecord.
type createRecordInput struct {
	Repo       string `json:"repo"`
	Collection string `json:"collection"`
	Record     struct {
		Type      string `json:"$type"`
		Text      string `json:"text"`
		CreatedAt string `json:"createdAt"`
	} `json:"record"`
}

// fakePDS serves createSession, createRecord and getPosts. The last two reply
// with status; createRecord sends each body it accepts on the returned channel.
func fakePDS(t *testing.T, status int) (*httptest.Server, <-chan createRecordInput) {
	t.Helper()
	got := make(chan createRecordInput, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /xrpc/com.atproto.server.createSession", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Identifier, Password string }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Password != testPassword {
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"error":"AuthenticationRequired","message":"Invalid identifier or password"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"accessJwt":"access","refreshJwt":"refresh","did":"` + testDID + `","handle":"` + testHandle + `"}`))
	})
	mux.HandleFunc("POST /xrpc/com.atproto.repo.createRecord", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer access" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			w.Write([]byte(`{"error":"InternalServerError","message":"boom"}`))
			return
		}
		var in createRecordInput
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		got <- in
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"uri":"` + testURI + `","cid":"bafyreib"}`))
	})
	// getPosts knows testURI (all counts) and bareURI (no counts); any other URI is deleted.
	mux.HandleFunc("GET /xrpc/app.bsky.feed.getPosts", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer access" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			w.Write([]byte(`{"error":"InternalServerError","message":"boom"}`))
			return
		}
		counts := map[string]string{
			testURI: `,"likeCount":5,"repostCount":2,"replyCount":3,"quoteCount":1`,
			bareURI: ``,
		}
		var views []string
		for _, uri := range r.URL.Query()["uris"] {
			if c, ok := counts[uri]; ok {
				views = append(views, `{"uri":"`+uri+`","cid":"bafyreib","author":{"did":"`+testDID+`","handle":"`+testHandle+`"},`+
					`"record":{"$type":"app.bsky.feed.post","text":"hi","createdAt":"2026-12-04T10:00:00Z"},"indexedAt":"2026-12-04T10:00:00Z"`+c+`}`)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"posts":[` + strings.Join(views, ",") + `]}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, got
}

// directory resolves testHandle to the fake PDS.
func directory(pdsURL string) identity.Directory {
	dir := identity.NewMockDirectory()
	dir.Insert(identity.Identity{
		DID:      syntax.DID(testDID),
		Handle:   syntax.Handle(testHandle),
		Services: map[string]identity.ServiceEndpoint{"atproto_pds": {Type: "AtprotoPersonalDataServer", URL: pdsURL}},
	})
	return dir
}

func TestLogin(t *testing.T) {
	srv, _ := fakePDS(t, http.StatusOK)
	tests := []struct {
		name     string
		handle   string
		password string
		wantErr  bool
	}{
		{"valid", testHandle, testPassword, false},
		{"wrong password", testHandle, "nope", true},
		{"unknown handle", "other.test", testPassword, true},
		{"malformed handle", "not a handle", testPassword, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Login(context.Background(), directory(srv.URL), tt.handle, tt.password)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestPublish(t *testing.T) {
	srv, got := fakePDS(t, http.StatusOK)
	c, err := Login(context.Background(), directory(srv.URL), testHandle, testPassword)
	if err != nil {
		t.Fatalf("Login: %v", err)
	}

	uri, err := c.Publish(context.Background(), "hello bluesky")
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if uri != testURI {
		t.Errorf("uri = %q, want %q", uri, testURI)
	}

	in := <-got
	if in.Repo != testDID || in.Collection != "app.bsky.feed.post" {
		t.Errorf("repo/collection = %q/%q", in.Repo, in.Collection)
	}
	if in.Record.Type != "app.bsky.feed.post" || in.Record.Text != "hello bluesky" {
		t.Errorf("record = %+v", in.Record)
	}
	if _, err := time.Parse(time.RFC3339, in.Record.CreatedAt); err != nil {
		t.Errorf("createdAt %q is not RFC 3339: %v", in.Record.CreatedAt, err)
	}
}

func TestPublishServerError(t *testing.T) {
	srv, _ := fakePDS(t, http.StatusInternalServerError)
	c, err := Login(context.Background(), directory(srv.URL), testHandle, testPassword)
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if _, err := c.Publish(context.Background(), "hello"); err == nil {
		t.Fatal("Publish: want error on 500, got nil")
	}
}

func TestEngagement(t *testing.T) {
	srv, _ := fakePDS(t, http.StatusOK)
	c, err := Login(context.Background(), directory(srv.URL), testHandle, testPassword)
	if err != nil {
		t.Fatalf("Login: %v", err)
	}

	got, err := c.Engagement(context.Background(), []string{testURI, bareURI, deletedURI})
	if err != nil {
		t.Fatalf("Engagement: %v", err)
	}
	tests := []struct {
		name   string
		uri    string
		want   Engagement
		wantOK bool
	}{
		{"all counts", testURI, Engagement{Likes: 5, Reposts: 2, Replies: 3, Quotes: 1}, true},
		{"counts left out are zero", bareURI, Engagement{}, true},
		{"deleted post is missing", deletedURI, Engagement{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, ok := got[tt.uri]
			if ok != tt.wantOK || e != tt.want {
				t.Errorf("got %+v (present %v), want %+v (present %v)", e, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestEngagementServerError(t *testing.T) {
	srv, _ := fakePDS(t, http.StatusInternalServerError)
	c, err := Login(context.Background(), directory(srv.URL), testHandle, testPassword)
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if _, err := c.Engagement(context.Background(), []string{testURI}); err == nil {
		t.Fatal("Engagement: want error on 500, got nil")
	}
}
