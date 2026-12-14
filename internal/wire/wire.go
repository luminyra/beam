// Package wire holds HTTP helpers shared by the push providers.
package wire

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/luminyra/beam"
	"github.com/luminyra/beam/internal/token"
)

// MaxBody bounds the error responses the providers read.
const MaxBody = 64 << 10

// ReadBody reads at most MaxBody bytes of resp's body and closes it.
func ReadBody(resp *http.Response) []byte {
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, MaxBody))
	return body
}

// RetryAfter parses a Retry-After header given in seconds or as an HTTP
// date (RFC 9110, section 10.2.3). It returns zero when the header is
// absent, malformed or in the past.
func RetryAfter(h http.Header, now time.Time) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0
	}
	if seconds, err := strconv.ParseInt(v, 10, 64); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(min(seconds, int64(24*time.Hour/time.Second))) * time.Second
	}
	if at, err := http.ParseTime(v); err == nil && at.After(now) {
		return at.Sub(now)
	}
	return 0
}

// Transport classifies an error from http.Client.Do or a token source. A
// context that ended is Retryable, as is a network error or a temporary
// token failure; a rejected credential fails permanently.
func Transport(tok string, err error) beam.Result {
	res := beam.Result{Token: tok, Status: beam.Retryable, Err: err}
	if tokErr, ok := errors.AsType[*token.Error](err); ok && !tokErr.Temporary {
		res.Status = beam.Failed
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		res.Status = beam.Retryable
	}
	return res
}

// Result builds a result with the given status for a rejected request.
func Result(tok string, status beam.Status, e *beam.Error) beam.Result {
	return beam.Result{Token: tok, Status: status, Err: e}
}
