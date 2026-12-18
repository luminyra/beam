package token

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestCacheReusesAndRefreshes(t *testing.T) {
	clk := &clock{now: time.Unix(1_000_000, 0)}
	var fetches atomic.Int32
	c := Cache{Early: 5 * time.Minute, Now: clk.Now, Fetch: func(context.Context) (Token, error) {
		n := fetches.Add(1)
		return Token{Value: string(rune('a' + n - 1)), Expires: clk.Now().Add(time.Hour)}, nil
	}}
	get := func() string {
		v, err := c.Get(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if v := get(); v != "a" {
		t.Fatalf("first token %q", v)
	}
	clk.Add(54 * time.Minute)
	if v := get(); v != "a" {
		t.Errorf("token was replaced before its refresh time: %q", v)
	}
	clk.Add(time.Minute) // five minutes before expiry
	if v := get(); v != "b" {
		t.Errorf("token was not refreshed: %q", v)
	}
	c.Invalidate("stale") // not the cached token
	if v := get(); v != "b" {
		t.Errorf("Invalidate of another token dropped the cache: %q", v)
	}
	c.Invalidate("b")
	if v := get(); v != "c" {
		t.Errorf("Invalidate did not drop the token: %q", v)
	}
}

func TestCacheShortLifetimeRefreshesHalfway(t *testing.T) {
	clk := &clock{now: time.Unix(1_000_000, 0)}
	var fetches atomic.Int32
	c := Cache{Early: 5 * time.Minute, Now: clk.Now, Fetch: func(context.Context) (Token, error) {
		fetches.Add(1)
		return Token{Value: "t", Expires: clk.Now().Add(2 * time.Minute)}, nil
	}}
	c.Get(t.Context())
	clk.Add(59 * time.Second)
	c.Get(t.Context())
	if fetches.Load() != 1 {
		t.Errorf("fetched %d times before half the lifetime", fetches.Load())
	}
	clk.Add(time.Second)
	c.Get(t.Context())
	if fetches.Load() != 2 {
		t.Errorf("fetched %d times after half the lifetime", fetches.Load())
	}
}

func TestCacheSharesOneFetch(t *testing.T) {
	release := make(chan struct{})
	var fetches atomic.Int32
	c := Cache{Fetch: func(context.Context) (Token, error) {
		fetches.Add(1)
		<-release
		return Token{Value: "shared", Expires: time.Now().Add(time.Hour)}, nil
	}}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if v, err := c.Get(t.Context()); err != nil || v != "shared" {
				t.Errorf("Get = %q, %v", v, err)
			}
		})
	}
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()
	if fetches.Load() != 1 {
		t.Errorf("fetched %d times", fetches.Load())
	}
}

func TestCacheFetchError(t *testing.T) {
	boom := errors.New("boom")
	c := Cache{Fetch: func(context.Context) (Token, error) { return Token{}, boom }}
	if _, err := c.Get(t.Context()); !errors.Is(err, boom) {
		t.Errorf("err = %v", err)
	}
}

// A failed refresh keeps the cached token in use until it expires, retrying
// the refresh only every retryRefresh.
func TestCacheRefreshFailureKeepsValidToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		boom := errors.New("boom")
		var fetches atomic.Int32
		var failing atomic.Bool
		c := Cache{Early: 5 * time.Minute, Fetch: func(context.Context) (Token, error) {
			fetches.Add(1)
			if failing.Load() {
				return Token{}, boom
			}
			return Token{Value: fmt.Sprint(fetches.Load()), Expires: time.Now().Add(time.Hour)}, nil
		}}
		get := func(want string, wantFetches int32) {
			t.Helper()
			if v, err := c.Get(t.Context()); v != want || err != nil {
				t.Fatalf("Get = %q, %v, want %q", v, err, want)
			}
			if n := fetches.Load(); n != wantFetches {
				t.Fatalf("fetched %d times, want %d", n, wantFetches)
			}
		}
		get("1", 1)
		failing.Store(true)
		time.Sleep(56 * time.Minute) // within Early of expiry
		get("1", 2)
		get("1", 2) // no refresh before retryRefresh
		time.Sleep(retryRefresh)
		get("1", 3)
		time.Sleep(4 * time.Minute) // expired
		if _, err := c.Get(t.Context()); !errors.Is(err, boom) {
			t.Fatalf("err = %v", err)
		}
		failing.Store(false)
		get("5", 5)
	})
}

func post(t *testing.T, status int, body string) (Token, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" || r.FormValue("grant_type") != "client_credentials" {
			t.Errorf("request %v form %v", r.Header, r.Form)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	defer srv.Close()
	return Post(t.Context(), srv.Client(), srv.URL, url.Values{"grant_type": {"client_credentials"}}, time.Unix(1000, 0))
}

func TestPostExpiresIn(t *testing.T) {
	cases := map[string]time.Duration{
		`{"access_token":"x","expires_in":3599}`:      3599 * time.Second,
		`{"access_token":"x","expires_in":"86399"}`:   86399 * time.Second,
		`{"access_token":"x"}`:                        time.Hour,
		`{"access_token":"x","expires_in":null}`:      time.Hour,
		`{"access_token":"x","expires_in":999999999}`: 24 * time.Hour,
	}
	for body, want := range cases {
		tok, err := post(t, 200, body)
		if err != nil {
			t.Errorf("%s: %v", body, err)
			continue
		}
		if tok.Value != "x" || tok.Expires.Sub(time.Unix(1000, 0)) != want {
			t.Errorf("%s: token %+v, want lifetime %v", body, tok, want)
		}
	}
}

func TestPostErrors(t *testing.T) {
	cases := []struct {
		status    int
		body      string
		temporary bool
		message   string
	}{
		{400, `{"error":"invalid_grant","error_description":"Invalid JWT"}`, false, "token request: HTTP 400 invalid_grant: Invalid JWT"},
		{401, `not json`, false, "token request: HTTP 401"},
		{429, `{}`, true, "token request: HTTP 429"},
		{503, `{}`, true, "token request: HTTP 503"},
		{200, `{"expires_in":10}`, false, "token request: malformed token response"},
		{200, `{"access_token":"x","expires_in":"soon"}`, false, "token request: malformed expires_in"},
		{200, `{"access_token":"x","expires_in":-5}`, false, "token request: malformed expires_in"},
	}
	for _, c := range cases {
		_, err := post(t, c.status, c.body)
		tokErr, ok := errors.AsType[*Error](err)
		if !ok {
			t.Errorf("%d %s: err = %v", c.status, c.body, err)
			continue
		}
		if tokErr.Temporary != c.temporary || err.Error() != c.message {
			t.Errorf("%d %s: %q temporary=%t", c.status, c.body, err, tokErr.Temporary)
		}
	}
}

func TestPostTransportErrors(t *testing.T) {
	_, err := Post(t.Context(), http.DefaultClient, "http://[::1", nil, time.Now())
	if e, ok := errors.AsType[*Error](err); !ok || e.Temporary || errors.Unwrap(err) == nil {
		t.Errorf("bad URL: %v", err)
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	_, err = Post(t.Context(), srv.Client(), srv.URL, nil, time.Now())
	if e, ok := errors.AsType[*Error](err); !ok || !e.Temporary {
		t.Errorf("closed server: %v", err)
	}
	// A body that fails mid-read.
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.Write([]byte("{"))
	}))
	defer srv.Close()
	_, err = Post(t.Context(), srv.Client(), srv.URL, nil, time.Now())
	if e, ok := errors.AsType[*Error](err); !ok || !e.Temporary {
		t.Errorf("truncated body: %v", err)
	}
}

func TestBoundedFetch(t *testing.T) {
	c := Cache{Fetch: func(ctx context.Context) (Token, error) {
		d, ok := ctx.Deadline()
		if !ok || time.Until(d) > 30*time.Second {
			return Token{}, errors.New("no refresh timeout")
		}
		return Token{Value: "ok", Expires: time.Now().Add(time.Hour)}, nil
	}}
	if _, err := c.Get(t.Context()); err != nil {
		t.Fatal(err)
	}
}
