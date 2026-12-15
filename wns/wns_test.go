package wns

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luminyra/beam"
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

// fake serves the token endpoint at /token and channels at /channel.
type fake struct {
	*httptest.Server
	t      *testing.T
	clk    *clock
	tokens atomic.Int32
	form   chan map[string]string

	mu      sync.Mutex
	sends   []sent
	respond []func(http.ResponseWriter)
}

type sent struct {
	header http.Header
	body   string
	query  string
}

func newFake(t *testing.T) *fake {
	f := &fake{t: t, clk: &clock{now: time.Unix(1_765_000_000, 0)}, form: make(chan map[string]string, 16)}
	f.Server = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/token" {
		r.ParseForm()
		f.form <- map[string]string{
			"grant_type": r.PostForm.Get("grant_type"), "client_id": r.PostForm.Get("client_id"),
			"client_secret": r.PostForm.Get("client_secret"), "scope": r.PostForm.Get("scope"),
		}
		n := f.tokens.Add(1)
		// Entra ID sends expires_in as a string.
		fmt.Fprintf(w, `{"token_type":"Bearer","expires_in":"86399","ext_expires_in":"86399","access_token":"wns-%d"}`, n)
		return
	}
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.sends = append(f.sends, sent{header: r.Header.Clone(), body: string(body), query: r.URL.RawQuery})
	var respond func(http.ResponseWriter)
	if len(f.respond) > 0 {
		respond, f.respond = f.respond[0], f.respond[1:]
	}
	f.mu.Unlock()
	if respond != nil {
		respond(w)
		return
	}
	w.Header().Set("X-WNS-Msg-ID", "1ACD8E1A2B3C4D5E")
	w.Header().Set("X-WNS-Status", "received")
}

func (f *fake) queue(responses ...func(http.ResponseWriter)) {
	f.mu.Lock()
	f.respond = append(f.respond, responses...)
	f.mu.Unlock()
}

func (f *fake) last() sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sends) == 0 {
		f.t.Fatal("no send")
	}
	return f.sends[len(f.sends)-1]
}

func (f *fake) channel() string { return f.URL + "/channel?token=AwYAAABa5cJ3" }

func reply(status int, header ...string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		for i := 0; i+1 < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}
		w.WriteHeader(status)
	}
}

func newProvider(t *testing.T, f *fake) *Provider {
	t.Helper()
	p, err := New(Config{
		TenantID: "tenant", ClientID: "app-id", ClientSecret: "s3cret",
		TokenURL: f.URL + "/token", Client: f.Client(), Now: f.clk.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	p.allowHost = func(string) bool { return true }
	return p
}

func TestSendToast(t *testing.T) {
	f := newFake(t)
	p := newProvider(t, f)
	n := beam.Notification{Title: "Ada & Bob", Body: `<say "hi">`, Sound: "ms-winsoundevent:Notification.IM",
		TTL: time.Hour, Data: map[string]string{"conversation": "42", "from": "ada"}}
	res := p.Send(t.Context(), n, f.channel())
	if !res.OK() || res.ID != "1ACD8E1A2B3C4D5E" || res.Token != f.channel() {
		t.Fatalf("result = %+v", res)
	}
	form := <-f.form
	want := map[string]string{"grant_type": "client_credentials", "client_id": "app-id", "client_secret": "s3cret", "scope": Scope}
	for k, v := range want {
		if form[k] != v {
			t.Errorf("token form %s = %q, want %q", k, form[k], v)
		}
	}
	s := f.last()
	headers := map[string]string{
		"Authorization": "Bearer wns-1", "X-WNS-Type": "wns/toast", "Content-Type": "text/xml",
		"X-WNS-TTL": "3600", "X-WNS-Cache-Policy": "cache",
	}
	for k, v := range headers {
		if got := s.header.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if s.query != "token=AwYAAABa5cJ3" {
		t.Errorf("query = %q", s.query)
	}
	const wantBody = `<toast launch="conversation=42&amp;from=ada"><visual><binding template="ToastGeneric"><text>Ada &amp; Bob</text><text>&lt;say &#34;hi&#34;&gt;</text></binding></visual><audio src="ms-winsoundevent:Notification.IM"/></toast>`
	if s.body != wantBody {
		t.Errorf("body = %s\nwant   %s", s.body, wantBody)
	}
}

func TestSendRaw(t *testing.T) {
	f := newFake(t)
	p := newProvider(t, f)
	res := p.Send(t.Context(), beam.Notification{Silent: true, TTL: beam.NoStore, Data: map[string]string{"sync": "1", "a": "b"}}, f.channel())
	if !res.OK() {
		t.Fatalf("result = %+v", res)
	}
	s := f.last()
	if s.header.Get("X-WNS-Type") != "wns/raw" || s.header.Get("Content-Type") != "application/octet-stream" ||
		s.header.Get("X-WNS-Cache-Policy") != "no-cache" || s.header.Get("X-WNS-TTL") != "" {
		t.Errorf("headers = %v", s.header)
	}
	if s.body != `{"a":"b","sync":"1"}` {
		t.Errorf("body = %s", s.body)
	}
	p.Send(t.Context(), beam.Notification{Silent: true}, f.channel())
	if s := f.last(); s.body != `{}` || s.header.Get("X-WNS-Cache-Policy") != "" {
		t.Errorf("empty raw: body %s, headers %v", s.body, s.header)
	}
	p.Send(t.Context(), beam.Notification{Body: "plain", Sound: "default"}, f.channel())
	if s := f.last(); s.body != `<toast><visual><binding template="ToastGeneric"><text>plain</text></binding></visual></toast>` {
		t.Errorf("plain toast = %s", s.body)
	}
	if f.tokens.Load() != 1 {
		t.Errorf("fetched %d tokens for 3 sends", f.tokens.Load())
	}
}

func TestTokenRefresh(t *testing.T) {
	f := newFake(t)
	p := newProvider(t, f)
	p.Send(t.Context(), beam.Notification{Title: "x"}, f.channel())
	f.clk.Add(23 * time.Hour)
	p.Send(t.Context(), beam.Notification{Title: "x"}, f.channel())
	if f.tokens.Load() != 1 {
		t.Errorf("token refreshed early")
	}
	f.clk.Add(56 * time.Minute) // within five minutes of the 86399-second expiry
	p.Send(t.Context(), beam.Notification{Title: "x"}, f.channel())
	if f.tokens.Load() != 2 || f.last().header.Get("Authorization") != "Bearer wns-2" {
		t.Errorf("token not refreshed: %d", f.tokens.Load())
	}
}

func TestUnauthorizedRefreshesOnce(t *testing.T) {
	f := newFake(t)
	p := newProvider(t, f)
	f.queue(reply(401))
	if res := p.Send(t.Context(), beam.Notification{Title: "x"}, f.channel()); !res.OK() || f.tokens.Load() != 2 {
		t.Errorf("result %+v, %d tokens", res, f.tokens.Load())
	}
	f.queue(reply(401), reply(401))
	res := p.Send(t.Context(), beam.Notification{Title: "x"}, f.channel())
	if e, _ := res.Err.(*beam.Error); res.Status != beam.Retryable || e.Reason != "InvalidToken" || f.tokens.Load() != 3 {
		t.Errorf("result %+v, %d tokens", res, f.tokens.Load())
	}
}

func TestErrorMapping(t *testing.T) {
	f := newFake(t)
	p := newProvider(t, f)
	cases := []struct {
		status    int
		header    []string
		want      beam.Status
		reason    string
		wantAfter time.Duration
	}{
		{404, nil, beam.Unregistered, "ChannelNotFound", 0},
		{410, []string{"X-WNS-Error-Description", "Channel expired"}, beam.Unregistered, "ChannelExpired", 0},
		{406, []string{"Retry-After", "30"}, beam.Retryable, "Throttled", 30 * time.Second},
		{200, []string{"X-WNS-Status", "channelthrottled"}, beam.Retryable, "ChannelThrottled", 0},
		{503, []string{"Retry-After", "5"}, beam.Retryable, "Service Unavailable", 5 * time.Second},
		{500, nil, beam.Retryable, "Internal Server Error", 0},
		{400, nil, beam.Failed, "Bad Request", 0},
		{403, nil, beam.Failed, "Forbidden", 0},
		{413, nil, beam.Failed, "Request Entity Too Large", 0},
	}
	for _, c := range cases {
		f.queue(reply(c.status, c.header...))
		res := p.Send(t.Context(), beam.Notification{Title: "x"}, f.channel())
		e, ok := res.Err.(*beam.Error)
		if res.Status != c.want || res.RetryAfter != c.wantAfter || !ok || e.Reason != c.reason || e.StatusCode != c.status || e.Provider != "wns" {
			t.Errorf("%d %v: result = %+v (%v)", c.status, c.header, res, res.Err)
		}
	}
	f.queue(reply(410, "X-WNS-Error-Description", "Channel expired"))
	if res := p.Send(t.Context(), beam.Notification{Title: "x"}, f.channel()); res.Err.(*beam.Error).Message != "Channel expired" {
		t.Errorf("message = %v", res.Err)
	}
	f.queue(reply(200, "X-WNS-Status", "dropped"))
	if res := p.Send(t.Context(), beam.Notification{Title: "x"}, f.channel()); !res.OK() {
		t.Errorf("dropped: %+v", res)
	}
}

func TestChannelValidation(t *testing.T) {
	f := newFake(t)
	p, _ := New(Config{TenantID: "t", ClientID: "c", ClientSecret: "s", TokenURL: f.URL + "/token", Client: f.Client()})
	for _, channel := range []string{
		f.channel(), // not notify.windows.com
		"http://wns2-by3p.notify.windows.com/?token=x",
		"https://notify.windows.com.evil.example/?token=x",
		"://bad",
	} {
		res := p.Send(t.Context(), beam.Notification{Title: "x"}, channel)
		if e, _ := res.Err.(*beam.Error); res.Status != beam.Unregistered || e.Reason != "InvalidChannelURI" {
			t.Errorf("%s: result = %+v", channel, res)
		}
	}
	if len(f.sends) != 0 || f.tokens.Load() != 0 {
		t.Error("a request was sent for an invalid channel")
	}
	for host, want := range map[string]bool{
		"notify.windows.com": true, "wns2-by3p.notify.windows.com": true, "dm3p.notify.windows.com": true,
		"evilnotify.windows.com": false, "notify.windows.com.evil.example": false,
	} {
		if wnsHost(host) != want {
			t.Errorf("wnsHost(%q) = %t", host, !want)
		}
	}
}

func TestLocalFailures(t *testing.T) {
	f := newFake(t)
	p := newProvider(t, f)
	big := strings.Repeat("x", 5000)
	if res := p.Send(t.Context(), beam.Notification{Body: big}, f.channel()); res.Status != beam.Failed || res.Err.(*beam.Error).Reason != "PayloadTooLarge" {
		t.Errorf("too large: %+v", res)
	}
	if res := p.Send(t.Context(), beam.Notification{Silent: true, Data: map[string]string{"x": "\xff"}}, f.channel()); res.Status != beam.Failed {
		t.Errorf("invalid UTF-8: %+v", res)
	}
	if res := p.Send(t.Context(), beam.Notification{}, "https://x.notify.windows.com/\x7f"); res.Status != beam.Unregistered {
		t.Errorf("unparsable channel: %+v", res)
	}
	p.Send(t.Context(), beam.Notification{}, f.channel()) // caches a token
	f.Close()
	if res := p.Send(t.Context(), beam.Notification{}, f.channel()); res.Status != beam.Retryable {
		t.Errorf("closed server: %+v", res)
	}
}

func TestTokenFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		io.WriteString(w, `{"error":"invalid_client","error_description":"AADSTS7000215: Invalid client secret provided."}`)
	}))
	defer srv.Close()
	p, _ := New(Config{ClientID: "c", ClientSecret: "wrong", TokenURL: srv.URL, Client: srv.Client()})
	p.allowHost = func(string) bool { return true }
	res := p.Send(t.Context(), beam.Notification{}, "https://dm3p.notify.windows.com/?token=x")
	if res.Status != beam.Failed || !strings.Contains(res.Err.Error(), "invalid_client") {
		t.Errorf("result = %+v", res)
	}
}

func TestDefaults(t *testing.T) {
	p, err := New(Config{TenantID: "contoso", ClientID: "c", ClientSecret: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if p.client.Timeout != 30*time.Second || p.now == nil || p.tokenURL != "https://login.microsoftonline.com/contoso/oauth2/v2.0/token" || p.scope != Scope {
		t.Errorf("token URL %q scope %q", p.tokenURL, p.scope)
	}
	legacy, _ := New(Config{ClientID: "ms-app://S-1-15-2", ClientSecret: "s", TokenURL: LegacyTokenURL, Scope: LegacyScope})
	if legacy.tokenURL != LegacyTokenURL || legacy.scope != LegacyScope {
		t.Errorf("legacy token URL %q scope %q", legacy.tokenURL, legacy.scope)
	}
}

func TestValidate(t *testing.T) {
	cases := map[string]Config{
		"tenant_id":     {ClientID: "c", ClientSecret: "s"},
		"client_id":     {TenantID: "t", ClientSecret: "s"},
		"client_secret": {TenantID: "t", ClientID: "c"},
		"token_url":     {ClientID: "c", ClientSecret: "s", TokenURL: "login.live.com"},
	}
	for field, cfg := range cases {
		err := cfg.Validate()
		if err == nil || !strings.Contains(err.Error(), field) {
			t.Errorf("%s: Validate() = %v", field, err)
		}
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: New accepted it", field)
		}
	}
}

func TestShortTTL(t *testing.T) {
	f := newFake(t)
	p := newProvider(t, f)
	p.Send(t.Context(), beam.Notification{Body: "b", TTL: time.Nanosecond}, f.channel())
	if got := f.last().header.Get("X-WNS-TTL"); got != "1" {
		t.Fatal(got)
	}
}
