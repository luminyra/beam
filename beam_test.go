package beam_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/luminyra/beam"
	"github.com/luminyra/resil"
)

func sent(context.Context, beam.Notification, string) beam.Result {
	return beam.Result{Status: beam.Sent}
}

func TestStatusString(t *testing.T) {
	for s, want := range map[beam.Status]string{
		beam.Failed: "failed", beam.Sent: "sent", beam.Unregistered: "unregistered",
		beam.Retryable: "retryable", beam.Status(9): "status(9)",
	} {
		if got := s.String(); got != want {
			t.Errorf("%d.String() = %q, want %q", s, got, want)
		}
	}
}

func TestResultsHelpers(t *testing.T) {
	a := beam.Target{Provider: "apns", Token: "a"}
	b := beam.Target{Provider: "fcm", Token: "b"}
	c := beam.Target{Provider: "fcm", Token: "c"}
	rs := beam.Results{
		{Target: a, Status: beam.Unregistered},
		{Target: b, Status: beam.Retryable},
		{Target: c, Status: beam.Sent},
	}
	if got := rs.Unregistered(); !slices.Equal(got, []beam.Target{a}) {
		t.Errorf("Unregistered() = %v", got)
	}
	if got := rs.Retryable(); !slices.Equal(got, []beam.Target{b}) {
		t.Errorf("Retryable() = %v", got)
	}
	if !rs[2].OK() || rs[0].OK() {
		t.Error("OK() reports the wrong results")
	}
	var zero beam.Result
	if zero.OK() || zero.Status != beam.Failed {
		t.Error("a zero Result must not be a success")
	}
}

func TestErrorMessage(t *testing.T) {
	cases := []struct {
		err  beam.Error
		want string
	}{
		{beam.Error{Provider: "apns", StatusCode: 410, Reason: "Unregistered"}, "beam: apns: HTTP 410 Unregistered"},
		{beam.Error{Provider: "fcm", StatusCode: 404, Reason: "UNREGISTERED", Message: "gone"}, "beam: fcm: HTTP 404 UNREGISTERED: gone"},
		{beam.Error{Provider: "wns", StatusCode: 500}, "beam: wns: HTTP 500"},
	}
	for _, c := range cases {
		if got := c.err.Error(); got != c.want {
			t.Errorf("Error() = %q, want %q", got, c.want)
		}
	}
}

func TestDeliveryPriority(t *testing.T) {
	cases := []struct {
		n    beam.Notification
		want beam.Priority
	}{
		{beam.Notification{}, beam.High},
		{beam.Notification{Silent: true}, beam.Normal},
		{beam.Notification{Priority: beam.Normal}, beam.Normal},
		{beam.Notification{Silent: true, Priority: beam.High}, beam.High},
	}
	for _, c := range cases {
		if got := c.n.DeliveryPriority(); got != c.want {
			t.Errorf("%+v: DeliveryPriority() = %d, want %d", c.n, got, c.want)
		}
	}
}

func TestRouterDispatchesByProvider(t *testing.T) {
	var mu sync.Mutex
	seen := map[string][]string{}
	record := func(name string) beam.Sender {
		return beam.SenderFunc(func(_ context.Context, n beam.Notification, token string) beam.Result {
			mu.Lock()
			seen[name] = append(seen[name], token+":"+n.Title)
			mu.Unlock()
			return beam.Result{Status: beam.Sent, ID: name + "-" + token}
		})
	}
	r := beam.Router{Senders: map[string]beam.Sender{"apns": record("apns"), "fcm": record("fcm")}}
	targets := []beam.Target{{"apns", "a1"}, {"fcm", "f1"}, {"wns", "w1"}, {"apns", "a2"}}
	rs := r.Send(t.Context(), beam.Notification{Title: "hi"}, targets...)
	if len(rs) != len(targets) {
		t.Fatalf("got %d results", len(rs))
	}
	for i, res := range rs {
		if res.Target != targets[i] {
			t.Errorf("result %d target = %v, want %v", i, res.Target, targets[i])
		}
	}
	if rs[0].ID != "apns-a1" || rs[1].ID != "fcm-f1" || rs[3].ID != "apns-a2" {
		t.Errorf("IDs = %q %q %q", rs[0].ID, rs[1].ID, rs[3].ID)
	}
	if rs[2].Status != beam.Failed || !errors.Is(rs[2].Err, beam.ErrUnknownProvider) {
		t.Errorf("unknown provider: %+v", rs[2])
	}
	slices.Sort(seen["apns"])
	if !slices.Equal(seen["apns"], []string{"a1:hi", "a2:hi"}) || len(seen["fcm"]) != 1 {
		t.Errorf("seen = %v", seen)
	}
}

func TestRouterBoundsConcurrency(t *testing.T) {
	var inFlight, peak atomic.Int32
	slow := beam.SenderFunc(func(context.Context, beam.Notification, string) beam.Result {
		n := inFlight.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(time.Millisecond)
		inFlight.Add(-1)
		return beam.Result{Status: beam.Sent}
	})
	r := beam.Router{Senders: map[string]beam.Sender{"x": slow}, Concurrency: 3}
	targets := make([]beam.Target, 30)
	for i := range targets {
		targets[i] = beam.Target{Provider: "x", Token: "t"}
	}
	for _, res := range r.Send(t.Context(), beam.Notification{}, targets...) {
		if !res.OK() {
			t.Fatalf("result %+v", res)
		}
	}
	if p := peak.Load(); p > 3 || p < 1 {
		t.Errorf("peak concurrency = %d, want 1..3", p)
	}
}

func TestRouterEndedContext(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	stop := errors.New("shutting down")
	cancel(stop)
	r := beam.Router{Senders: map[string]beam.Sender{"x": beam.SenderFunc(sent)}}
	rs := r.Send(ctx, beam.Notification{}, beam.Target{Provider: "x", Token: "t"})
	if rs[0].Status != beam.Retryable || !errors.Is(rs[0].Err, stop) || rs[0].Token != "t" {
		t.Errorf("result = %+v", rs[0])
	}
	r.Retry = &resil.Retry{}
	rs = r.Send(ctx, beam.Notification{}, beam.Target{Provider: "x", Token: "t"})
	if rs[0].Status != beam.Retryable || !errors.Is(rs[0].Err, stop) {
		t.Errorf("with retry, result = %+v", rs[0])
	}
}

func TestRouterRetryStopsWhenContextEnds(t *testing.T) {
	// The sender's context ends during the first attempt.
	ctx, cancel := context.WithCancel(t.Context())
	r := beam.Router{
		Senders: map[string]beam.Sender{"x": beam.SenderFunc(sent)},
		Retry:   &resil.Retry{OnRetry: func(int, error, time.Duration) {}},
	}
	r.Senders["y"] = beam.SenderFunc(func(context.Context, beam.Notification, string) beam.Result {
		cancel()
		return beam.Result{Status: beam.Retryable}
	})
	rs := r.Send(ctx, beam.Notification{}, beam.Target{Provider: "y", Token: "t"})
	if rs[0].Status != beam.Retryable {
		t.Errorf("result = %+v", rs[0])
	}
}

func TestRouterInvalidRetry(t *testing.T) {
	r := beam.Router{
		Senders: map[string]beam.Sender{"x": beam.SenderFunc(sent)},
		Retry:   &resil.Retry{Attempts: -1},
	}
	rs := r.Send(t.Context(), beam.Notification{}, beam.Target{Provider: "x", Token: "t"})
	if rs[0].Status != beam.Failed || rs[0].Err == nil || rs[0].Target.Provider != "x" {
		t.Errorf("result = %+v", rs[0])
	}
}

// flaky returns the given results in turn, then Sent.
func flaky(results ...beam.Result) (beam.Sender, *atomic.Int32) {
	var calls atomic.Int32
	return beam.SenderFunc(func(context.Context, beam.Notification, string) beam.Result {
		i := int(calls.Add(1)) - 1
		if i < len(results) {
			return results[i]
		}
		return beam.Result{Status: beam.Sent, ID: "ok"}
	}), &calls
}

func TestRouterRetriesRetryable(t *testing.T) {
	sender, calls := flaky(beam.Result{Status: beam.Retryable}, beam.Result{Status: beam.Retryable})
	r := beam.Router{Senders: map[string]beam.Sender{"x": sender}, Retry: &resil.Retry{Delay: time.Microsecond}}
	rs := r.Send(t.Context(), beam.Notification{}, beam.Target{Provider: "x", Token: "t"})
	if !rs[0].OK() || rs[0].ID != "ok" || calls.Load() != 3 {
		t.Errorf("result = %+v after %d calls", rs[0], calls.Load())
	}
}

func TestRouterDoesNotRetryOtherStatuses(t *testing.T) {
	for _, status := range []beam.Status{beam.Failed, beam.Unregistered} {
		sender, calls := flaky(beam.Result{Status: status})
		r := beam.Router{Senders: map[string]beam.Sender{"x": sender}, Retry: &resil.Retry{Delay: time.Microsecond}}
		rs := r.Send(t.Context(), beam.Notification{}, beam.Target{Provider: "x", Token: "t"})
		if rs[0].Status != status || calls.Load() != 1 {
			t.Errorf("%v: result = %+v after %d calls", status, rs[0], calls.Load())
		}
	}
}

func TestRouterReturnsLastRetryable(t *testing.T) {
	sender, calls := flaky(beam.Result{Status: beam.Retryable, ID: "1"}, beam.Result{Status: beam.Retryable, ID: "2"})
	r := beam.Router{Senders: map[string]beam.Sender{"x": sender}, Retry: &resil.Retry{Attempts: 2, Delay: time.Microsecond}}
	rs := r.Send(t.Context(), beam.Notification{}, beam.Target{Provider: "x", Token: "t"})
	if rs[0].Status != beam.Retryable || rs[0].ID != "2" || calls.Load() != 2 {
		t.Errorf("result = %+v after %d calls", rs[0], calls.Load())
	}
}

func TestRouterHonorsRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sender, calls := flaky(beam.Result{Status: beam.Retryable, RetryAfter: 10 * time.Second})
		r := beam.Router{Senders: map[string]beam.Sender{"x": sender}, Retry: &resil.Retry{Delay: time.Second}}
		start := time.Now()
		rs := r.Send(t.Context(), beam.Notification{}, beam.Target{Provider: "x", Token: "t"})
		if !rs[0].OK() || calls.Load() != 2 {
			t.Fatalf("result = %+v after %d calls", rs[0], calls.Load())
		}
		// One second of backoff plus the rest of the Retry-After.
		if waited := time.Since(start); waited != 10*time.Second {
			t.Errorf("waited %v, want 10s", waited)
		}
	})
}

func TestRouterReportsTheWholeWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sender, _ := flaky(beam.Result{Status: beam.Retryable, RetryAfter: 10 * time.Second}, beam.Result{Status: beam.Retryable})
		var waits []time.Duration
		r := beam.Router{Senders: map[string]beam.Sender{"x": sender}, Retry: &resil.Retry{
			Delay:   time.Second,
			OnRetry: func(_ int, _ error, wait time.Duration) { waits = append(waits, wait) },
		}}
		start := time.Now()
		rs := r.Send(t.Context(), beam.Notification{}, beam.Target{Provider: "x", Token: "t"})
		if !rs[0].OK() || time.Since(start) != 12*time.Second {
			t.Errorf("result = %+v after %v", rs[0], time.Since(start))
		}
		// The Retry-After is longer than the first backoff; the second
		// result has none, so its backoff applies.
		if !slices.Equal(waits, []time.Duration{10 * time.Second, 2 * time.Second}) {
			t.Errorf("OnRetry waits = %v", waits)
		}
	})
}

func TestRouterStopsOnLongRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sender, calls := flaky(beam.Result{Status: beam.Retryable, RetryAfter: 2 * time.Minute})
		r := beam.Router{Senders: map[string]beam.Sender{"x": sender}, Retry: &resil.Retry{}}
		rs := r.Send(t.Context(), beam.Notification{}, beam.Target{Provider: "x", Token: "t"})
		if rs[0].Status != beam.Retryable || rs[0].RetryAfter != 2*time.Minute || calls.Load() != 1 {
			t.Errorf("result = %+v after %d calls", rs[0], calls.Load())
		}
		r.MaxRetryAfter = 3 * time.Minute
		calls.Store(0)
		rs = r.Send(t.Context(), beam.Notification{}, beam.Target{Provider: "x", Token: "t"})
		if !rs[0].OK() {
			t.Errorf("with a larger MaxRetryAfter, result = %+v", rs[0])
		}
	})
}

func TestRouterRetryAfterInterrupted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		sender, calls := flaky(beam.Result{Status: beam.Retryable, RetryAfter: 30 * time.Second})
		r := beam.Router{Senders: map[string]beam.Sender{"x": sender}, Retry: &resil.Retry{Delay: time.Second}}
		rs := r.Send(ctx, beam.Notification{}, beam.Target{Provider: "x", Token: "t"})
		if rs[0].Status != beam.Retryable || rs[0].RetryAfter != 30*time.Second || calls.Load() != 1 {
			t.Errorf("result = %+v after %d calls", rs[0], calls.Load())
		}
	})
}

func TestRouterNilSender(t *testing.T) {
	r := beam.Router{Senders: map[string]beam.Sender{"x": nil}}
	rs := r.Send(t.Context(), beam.Notification{}, beam.Target{Provider: "x"})
	if !errors.Is(rs[0].Err, beam.ErrUnknownProvider) {
		t.Errorf("result = %+v", rs[0])
	}
}

func TestRouterNoTargets(t *testing.T) {
	var r beam.Router
	if rs := r.Send(t.Context(), beam.Notification{}); len(rs) != 0 {
		t.Errorf("got %d results", len(rs))
	}
}
