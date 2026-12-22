package beam

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/luminyra/conc"
	"github.com/luminyra/errs"
	"github.com/luminyra/resil"
)

// Sender sends a notification to one device token. The apns, fcm and wns
// packages provide one each; a provider for another push service, such as a
// vendor channel for Android phones sold in China, implements the same
// interface.
//
// Send must classify every outcome in the returned Result and honor ctx.
// It must be safe for concurrent use. The Router fills in Result.Target, so
// Send may leave it empty.
type Sender interface {
	Send(ctx context.Context, n Notification, token string) Result
}

// SenderFunc adapts a function to the Sender interface.
type SenderFunc func(ctx context.Context, n Notification, token string) Result

// Send calls f.
func (f SenderFunc) Send(ctx context.Context, n Notification, token string) Result {
	return f(ctx, n, token)
}

// ErrUnknownProvider reports a Target whose provider has no Sender.
var ErrUnknownProvider = errs.Sentinel("beam: unknown provider", errs.Code.Attr("BEAM_UNKNOWN_PROVIDER"))

// DefaultConcurrency is the number of sends a Router runs at once when its
// Concurrency is zero.
const DefaultConcurrency = 64

// DefaultMaxRetryAfter is the longest Retry-After a Router waits for when
// its MaxRetryAfter is zero.
const DefaultMaxRetryAfter = time.Minute

// Router sends a notification to many targets through the Sender named by
// each target's provider. The zero value has no senders; set Senders before
// the first Send and do not change it afterwards. A Router is safe for
// concurrent use.
type Router struct {
	// Senders maps provider names to senders, for example "apns", "apns_voip",
	// "fcm" and "wns". The names are yours: store each device token with the
	// name of the provider that issued it.
	Senders map[string]Sender

	// Concurrency bounds the sends in flight for one call to Send. Zero means
	// DefaultConcurrency.
	Concurrency int

	// Retry, when set, sends again to targets whose result is Retryable,
	// waiting its backoff or the result's RetryAfter, whichever is longer.
	// Nil sends once. Only Retryable results are retried; Retry.Retryable and
	// Retry.WaitFor are ignored.
	Retry *resil.Retry

	// MaxRetryAfter caps the Retry-After a retry waits for. A longer
	// Retry-After ends the retries and returns the Retryable result, so the
	// caller can schedule it. Zero means DefaultMaxRetryAfter.
	MaxRetryAfter time.Duration
}

// Send sends n to every target with bounded concurrency and returns one
// Result per target, in order. It always returns len(targets) results: a
// target whose provider is unknown fails with ErrUnknownProvider, and a
// target not reached before ctx ended is Retryable with the context's cause.
func (r *Router) Send(ctx context.Context, n Notification, targets ...Target) Results {
	results := make(Results, len(targets))
	done := make([]bool, len(targets))
	limit := r.Concurrency
	if limit <= 0 {
		limit = DefaultConcurrency
	}
	indexes := make([]int, len(targets))
	for i := range indexes {
		indexes[i] = i
	}
	// The callbacks never fail, so ForEach only stops early when ctx ends.
	_ = conc.Parallel{Limit: limit}.ForEach(ctx, indexes, func(ctx context.Context, i int) error {
		results[i] = r.send(ctx, n, targets[i])
		done[i] = true
		return nil
	})
	for i, ok := range done {
		if !ok {
			results[i] = Result{Target: targets[i], Status: Retryable, Err: context.Cause(ctx)}
		}
	}
	return results
}

// errRetryable marks a Retryable result for resil.Retry.
var errRetryable = errors.New("beam: retryable")

func (r *Router) send(ctx context.Context, n Notification, target Target) Result {
	sender, ok := r.Senders[target.Provider]
	if !ok || sender == nil {
		return Result{Target: target, Status: Failed, Err: fmt.Errorf("%w %q", ErrUnknownProvider, target.Provider)}
	}
	once := func(ctx context.Context) Result {
		res := sender.Send(ctx, n, target.Token)
		res.Target = target
		return res
	}
	if r.Retry == nil {
		return once(ctx)
	}
	retry := *r.Retry
	maxWait := r.MaxRetryAfter
	if maxWait <= 0 {
		maxWait = DefaultMaxRetryAfter
	}
	var last Result
	attempted := false
	retry.Retryable = func(err error) bool { return errors.Is(err, errRetryable) }
	retry.WaitFor = func(attempt int, _ error) (time.Duration, bool) {
		return max(retry.Backoff(attempt), last.RetryAfter), true
	}
	res, err := retry.Get(ctx, func(ctx context.Context) (Result, error) {
		last, attempted = once(ctx), true
		switch {
		case last.Status != Retryable:
			return last, nil
		case last.RetryAfter > maxWait:
			return last, resil.Stop(errRetryable)
		}
		return last, errRetryable
	})
	if !attempted {
		// An invalid Retry, or a context that had already ended.
		status := Failed
		if ctx.Err() != nil {
			status = Retryable
		}
		return Result{Target: target, Status: status, Err: err}
	}
	return res
}
