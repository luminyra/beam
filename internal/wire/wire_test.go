package wire

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/luminyra/beam"
	"github.com/luminyra/beam/internal/token"
)

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	cases := map[string]time.Duration{
		"":                              0,
		"30":                            30 * time.Second,
		" 5 ":                           5 * time.Second,
		"0":                             0,
		"-3":                            0,
		"9999999":                       24 * time.Hour,
		"soon":                          0,
		"Mon, 14 Dec 2026 12:01:00 GMT": time.Minute,
		"Mon, 14 Dec 2026 11:00:00 GMT": 0,
	}
	for v, want := range cases {
		h := http.Header{}
		if v != "" {
			h.Set("Retry-After", v)
		}
		if got := RetryAfter(h, now); got != want {
			t.Errorf("RetryAfter(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestTransport(t *testing.T) {
	cases := []struct {
		err  error
		want beam.Status
	}{
		{errors.New("connection reset"), beam.Retryable},
		{&token.Error{StatusCode: 503, Temporary: true}, beam.Retryable},
		{&token.Error{StatusCode: 400}, beam.Failed},
		{fmt.Errorf("wrapped: %w", &token.Error{StatusCode: 401}), beam.Failed},
		{context.DeadlineExceeded, beam.Retryable},
		{&token.Error{Err: context.Canceled}, beam.Retryable},
	}
	for _, c := range cases {
		res := Transport("tok", c.err)
		if res.Status != c.want || res.Token != "tok" || res.Err != c.err {
			t.Errorf("Transport(%v) = %+v, want %v", c.err, res, c.want)
		}
	}
}

func TestResult(t *testing.T) {
	e := &beam.Error{Provider: "x"}
	res := Result("tok", beam.Unregistered, e)
	if res.Token != "tok" || res.Status != beam.Unregistered || res.Err != e {
		t.Errorf("Result = %+v", res)
	}
}
