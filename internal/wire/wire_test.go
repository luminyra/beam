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
	type want struct {
		wait time.Duration
		ok   bool
	}
	cases := map[string]want{
		"":                              {0, false},
		"30":                            {30 * time.Second, true},
		" 5 ":                           {5 * time.Second, true},
		"0":                             {0, true},
		"-3":                            {0, false},
		"+5":                            {0, false},
		"9999999":                       {24 * time.Hour, true},
		"99999999999999999999":          {24 * time.Hour, true},
		"soon":                          {0, false},
		"Mon, 14 Dec 2026 12:01:00 GMT": {time.Minute, true},
		"Mon, 14 Dec 2026 11:00:00 GMT": {0, true},
		"Mon, 13 Dec 2027 12:00:00 GMT": {24 * time.Hour, true},
	}
	for v, w := range cases {
		h := http.Header{}
		if v != "" {
			h.Set("Retry-After", v)
		}
		if got, ok := RetryAfter(h, now); got != w.wait || ok != w.ok {
			t.Errorf("RetryAfter(%q) = %v, %v, want %v, %v", v, got, ok, w.wait, w.ok)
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
