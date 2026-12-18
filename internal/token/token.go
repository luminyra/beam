// Package token caches OAuth 2.0 access tokens for the push providers and
// fetches them from token endpoints.
package token

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/luminyra/conc"
)

// Token is an access token and the time it expires.
type Token struct {
	Value   string
	Expires time.Time
}

// Cache holds one access token, refreshing it shortly before it expires.
// Concurrent callers that find no usable token share one fetch. The zero
// value is not usable; set Fetch.
type Cache struct {
	// Fetch obtains a new token. It runs with a context that callers cannot
	// cancel, with its own 30-second deadline.
	Fetch func(ctx context.Context) (Token, error)
	// Early is how long before expiry a token is replaced.
	Early time.Duration
	// Now supplies the time. Nil uses time.Now.
	Now func() time.Time

	mu        sync.Mutex
	cached    Token
	refreshAt time.Time
	flight    conc.Singleflight[struct{}, Token]
}

func (c *Cache) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// retryRefresh is how long a cached token that failed to refresh is used
// before the refresh is tried again.
const retryRefresh = 10 * time.Second

// Get returns a cached token that is not about to expire, or fetches one.
// When the fetch fails, a cached token that has not expired is returned
// instead, and the fetch is tried again after retryRefresh; the error is
// returned only when no such token remains.
func (c *Cache) Get(ctx context.Context) (string, error) {
	c.mu.Lock()
	tok, refreshAt := c.cached, c.refreshAt
	c.mu.Unlock()
	if tok.Value != "" && c.now().Before(refreshAt) {
		return tok.Value, nil
	}
	tok, err := c.flight.Do(ctx, struct{}{}, func(ctx context.Context) (Token, error) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		tok, err := c.Fetch(ctx)
		if err != nil {
			c.mu.Lock()
			if retry := c.now().Add(retryRefresh); c.cached.Value != "" {
				if c.cached.Expires.Before(retry) {
					retry = c.cached.Expires
				}
				c.refreshAt = retry
			}
			c.mu.Unlock()
			return Token{}, err
		}
		// Replace the token Early before it expires, or halfway through its
		// lifetime if that is shorter.
		now := c.now()
		early := min(c.Early, tok.Expires.Sub(now)/2)
		c.mu.Lock()
		c.cached, c.refreshAt = tok, tok.Expires.Add(-early)
		c.mu.Unlock()
		return tok, nil
	})
	if err != nil {
		c.mu.Lock()
		cached := c.cached
		c.mu.Unlock()
		if cached.Value != "" && c.now().Before(cached.Expires) {
			return cached.Value, nil
		}
	}
	return tok.Value, err
}

// Invalidate drops value if it is still the cached token, so that the next
// Get fetches a new one. A token rejected by the push service is
// invalidated this way; a concurrent refresh is not undone.
func (c *Cache) Invalidate(value string) {
	c.mu.Lock()
	if c.cached.Value == value {
		c.cached, c.refreshAt = Token{}, time.Time{}
	}
	c.mu.Unlock()
}

// Error is a failed token request. Temporary reports whether trying again
// later can succeed: true for network errors, throttling and server errors,
// false when the endpoint rejected the credentials.
type Error struct {
	StatusCode int
	Code       string // the OAuth error code, such as invalid_grant
	Message    string
	Err        error // a transport error
	Temporary  bool
}

func (e *Error) Error() string {
	switch {
	case e.Err != nil:
		return "token request: " + e.Err.Error()
	case e.Code != "":
		return fmt.Sprintf("token request: HTTP %d %s: %s", e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("token request: HTTP %d", e.StatusCode)
}

func (e *Error) Unwrap() error { return e.Err }

// maxResponse bounds a token response body.
const maxResponse = 1 << 20

// Post sends form to endpoint and parses an RFC 6749 token response. A
// missing expires_in counts as one hour. expires_in may be a number or a
// string of digits, as Microsoft Entra ID sends it.
func Post(ctx context.Context, client *http.Client, endpoint string, form url.Values, now time.Time) (Token, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return Token{}, &Error{Err: err}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return Token{}, &Error{Err: err, Temporary: true}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return Token{}, &Error{Err: err, Temporary: true}
	}
	var out struct {
		AccessToken string         `json:"access_token"`
		ExpiresIn   jsontext.Value `json:"expires_in"`
		Error       string         `json:"error"`
		Description string         `json:"error_description"`
	}
	if resp.StatusCode != http.StatusOK {
		_ = json.Unmarshal(body, &out)
		return Token{}, &Error{
			StatusCode: resp.StatusCode, Code: out.Error, Message: out.Description,
			Temporary: resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500,
		}
	}
	if err := json.Unmarshal(body, &out); err != nil || out.AccessToken == "" {
		return Token{}, &Error{StatusCode: resp.StatusCode, Err: errors.New("malformed token response")}
	}
	lifetime := time.Hour
	if raw := strings.Trim(string(out.ExpiresIn), `"`); raw != "" && raw != "null" {
		seconds, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || seconds <= 0 {
			return Token{}, &Error{StatusCode: resp.StatusCode, Err: errors.New("malformed expires_in")}
		}
		lifetime = time.Duration(min(seconds, int64(24*time.Hour/time.Second))) * time.Second
	}
	return Token{Value: out.AccessToken, Expires: now.Add(lifetime)}, nil
}
