// Package wire holds HTTP helpers shared by the push providers.
package wire

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/luminyra/beam"
	"github.com/luminyra/beam/internal/token"
	"github.com/luminyra/resil"
)

// MaxBody bounds the error responses the providers read.
const MaxBody = 64 << 10

// ReadBody reads at most MaxBody bytes of resp's body and closes it.
func ReadBody(resp *http.Response) []byte {
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, MaxBody))
	return body
}

// MaxRetryAfter caps the Retry-After a provider reports.
const MaxRetryAfter = 24 * time.Hour

// RetryAfter parses a Retry-After header with resil.ParseRetryAfter, capped
// at MaxRetryAfter. ok is false when the header is absent or malformed; a
// zero wait with ok true means the service asked for no delay.
func RetryAfter(h http.Header, now time.Time) (wait time.Duration, ok bool) {
	wait, ok = resil.ParseRetryAfter(h.Get("Retry-After"), now)
	return min(wait, MaxRetryAfter), ok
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
