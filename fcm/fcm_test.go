package fcm

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	json "encoding/json/v2"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luminyra/beam"
)

var (
	keyOnce sync.Once
	rsaKey  *rsa.PrivateKey
	keyPEM  string
)

func testKey(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	keyOnce.Do(func() {
		rsaKey, _ = rsa.GenerateKey(rand.Reader, 2048)
		der, _ := x509.MarshalPKCS8PrivateKey(rsaKey)
		keyPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	})
	return rsaKey, keyPEM
}

func credentials(t *testing.T, tokenURI string) string {
	t.Helper()
	_, pemKey := testKey(t)
	doc, _ := json.Marshal(map[string]string{
		"type": "service_account", "project_id": "chat-prod", "private_key_id": "kid-1",
		"private_key": pemKey, "client_email": "push@chat-prod.iam.gserviceaccount.com", "token_uri": tokenURI,
	})
	return string(doc)
}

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

// fake serves Google's token endpoint at /token and FCM at /v1/.
type fake struct {
	*httptest.Server
	t          *testing.T
	clk        *clock
	tokens     atomic.Int32 // access tokens issued
	tokenGate  chan struct{}
	tokenReply func(w http.ResponseWriter) bool // handles the token request when it returns true

	mu       sync.Mutex
	sends    []sent
	respond  []func(w http.ResponseWriter) // one per send, then 200
	tokenURL string
}

type sent struct {
	path, authorization string
	body                map[string]any
}

func newFake(t *testing.T) *fake {
	f := &fake{t: t, clk: &clock{now: time.Unix(1_765_000_000, 0)}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	f.tokenURL = f.URL + "/token"
	t.Cleanup(f.Close)
	return f
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	t := f.t
	if r.URL.Path == "/token" {
		if f.tokenGate != nil {
			<-f.tokenGate
		}
		if f.tokenReply != nil && f.tokenReply(w) {
			return
		}
		f.checkAssertion(r)
		n := f.tokens.Add(1)
		fmt.Fprintf(w, `{"access_token":"access-%d","expires_in":3599,"token_type":"Bearer"}`, n)
		return
	}
	var body map[string]any
	data, _ := io.ReadAll(r.Body)
	if err := json.Unmarshal(data, &body); err != nil {
		t.Errorf("send body %q: %v", data, err)
	}
	if r.Header.Get("Content-Type") != "application/json; charset=utf-8" || r.Method != http.MethodPost {
		t.Errorf("send %s with %q", r.Method, r.Header.Get("Content-Type"))
	}
	f.mu.Lock()
	f.sends = append(f.sends, sent{path: r.URL.Path, authorization: r.Header.Get("Authorization"), body: body})
	var respond func(http.ResponseWriter)
	if len(f.respond) > 0 {
		respond, f.respond = f.respond[0], f.respond[1:]
	}
	f.mu.Unlock()
	if respond != nil {
		respond(w)
		return
	}
	io.WriteString(w, `{"name":"projects/chat-prod/messages/0:1500415314455276%31bd1c9631bd1c96"}`)
}

func (f *fake) checkAssertion(r *http.Request) {
	t := f.t
	if err := r.ParseForm(); err != nil {
		t.Fatal(err)
	}
	if g := r.PostForm.Get("grant_type"); g != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
		t.Errorf("grant_type = %q", g)
	}
	parts := strings.Split(r.PostForm.Get("assertion"), ".")
	if len(parts) != 3 {
		t.Fatalf("assertion has %d parts", len(parts))
	}
	h, _ := base64.RawURLEncoding.DecodeString(parts[0])
	c, _ := base64.RawURLEncoding.DecodeString(parts[1])
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	var header, claims map[string]any
	json.Unmarshal(h, &header)
	json.Unmarshal(c, &claims)
	if header["alg"] != "RS256" || header["typ"] != "JWT" || header["kid"] != "kid-1" {
		t.Errorf("header = %v", header)
	}
	now := float64(f.clk.Now().Unix())
	if claims["iss"] != "push@chat-prod.iam.gserviceaccount.com" || claims["scope"] != Scope ||
		claims["aud"] != f.tokenURL || claims["iat"] != now || claims["exp"] != now+3600 {
		t.Errorf("claims = %v", claims)
	}
	key, _ := testKey(t)
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], sig); err != nil {
		t.Errorf("assertion signature: %v", err)
	}
}

func (f *fake) queue(responses ...func(w http.ResponseWriter)) {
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

func reply(status int, body string, header ...string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		for i := 0; i+1 < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

func fcmError(code int, status, errorCode string, field string) string {
	details := []map[string]any{}
	if errorCode != "" {
		details = append(details, map[string]any{"@type": "type.googleapis.com/google.firebase.fcm.v1.FcmError", "errorCode": errorCode})
	}
	if field != "" {
		details = append(details, map[string]any{"@type": "type.googleapis.com/google.rpc.BadRequest",
			"fieldViolations": []map[string]string{{"field": field, "description": "Invalid registration token"}}})
	}
	doc, _ := json.Marshal(map[string]any{"error": map[string]any{"code": code, "message": "error message", "status": status, "details": details}})
	return string(doc)
}

func newProvider(t *testing.T, f *fake, mutate ...func(*Config)) *Provider {
	t.Helper()
	cfg := Config{Credentials: credentials(t, f.tokenURL), Endpoint: f.URL, Client: f.Client(), Now: f.clk.Now}
	for _, m := range mutate {
		m(&cfg)
	}
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSendAlert(t *testing.T) {
	f := newFake(t)
	p := newProvider(t, f, func(c *Config) { c.Channel = "messages" })
	n := beam.Notification{
		Title: "Ada", Body: "Lunch?", Badge: new(3), Sound: "default", Category: "OPEN_CHAT",
		Thread: "c42", Collapse: "c42", TTL: 90 * time.Minute, Data: map[string]string{"conversation": "42"},
	}
	res := p.Send(t.Context(), n, "reg-token")
	if !res.OK() || res.ID != "projects/chat-prod/messages/0:1500415314455276%31bd1c9631bd1c96" || res.Token != "reg-token" {
		t.Fatalf("result = %+v", res)
	}
	s := f.last()
	if s.path != "/v1/projects/chat-prod/messages:send" || s.authorization != "Bearer access-1" {
		t.Errorf("path %q authorization %q", s.path, s.authorization)
	}
	got, _ := json.Marshal(s.body, json.Deterministic(true))
	const want = `{"message":{"android":{"collapse_key":"c42","notification":{"channel_id":"messages","click_action":"OPEN_CHAT","notification_count":3,"sound":"default","tag":"c42"},"priority":"HIGH","ttl":"5400s"},"apns":{"payload":{"aps":{"badge":3,"category":"OPEN_CHAT","sound":"default","thread-id":"c42"}}},"data":{"conversation":"42"},"notification":{"body":"Lunch?","title":"Ada"},"token":"reg-token"}}`
	if string(got) != want {
		t.Errorf("body = %s\nwant   %s", got, want)
	}
}

func TestSendSilentAndOptions(t *testing.T) {
	f := newFake(t)
	p := newProvider(t, f, func(c *Config) { c.ValidateOnly = true; c.ProjectID = "other" })
	n := beam.Notification{Silent: true, TTL: beam.NoStore, MutableContent: true, Channel: "ignored", Data: map[string]string{"sync": "1"}}
	if res := p.Send(t.Context(), n, "reg-token"); !res.OK() {
		t.Fatalf("result = %+v", res)
	}
	s := f.last()
	got, _ := json.Marshal(s.body, json.Deterministic(true))
	const want = `{"message":{"android":{"priority":"NORMAL","ttl":"0s"},"apns":{"headers":{"apns-priority":"5","apns-push-type":"background"},"payload":{"aps":{"content-available":1,"mutable-content":1}}},"data":{"sync":"1"},"token":"reg-token"},"validate_only":true}`
	if string(got) != want || s.path != "/v1/projects/other/messages:send" {
		t.Errorf("%s body = %s\nwant   %s", s.path, got, want)
	}
	// TTL is capped at four weeks, and a plain notification has no apns block.
	p.Send(t.Context(), beam.Notification{Body: "b", TTL: 60 * 24 * time.Hour}, "reg-token")
	got, _ = json.Marshal(f.last().body, json.Deterministic(true))
	const want2 = `{"message":{"android":{"priority":"HIGH","ttl":"2419200s"},"notification":{"body":"b"},"token":"reg-token"},"validate_only":true}`
	if string(got) != want2 {
		t.Errorf("body = %s\nwant   %s", got, want2)
	}
}

func TestAccessTokenCachedAndRefreshed(t *testing.T) {
	f := newFake(t)
	p := newProvider(t, f)
	for range 3 {
		p.Send(t.Context(), beam.Notification{Title: "x"}, "reg")
	}
	if f.tokens.Load() != 1 {
		t.Fatalf("fetched %d access tokens for 3 sends", f.tokens.Load())
	}
	f.clk.Add(53 * time.Minute)
	p.Send(t.Context(), beam.Notification{Title: "x"}, "reg")
	if f.tokens.Load() != 1 {
		t.Errorf("token refreshed 6 minutes before expiry")
	}
	f.clk.Add(2 * time.Minute) // within five minutes of expiry
	p.Send(t.Context(), beam.Notification{Title: "x"}, "reg")
	if f.tokens.Load() != 2 || f.last().authorization != "Bearer access-2" {
		t.Errorf("token not refreshed: %d fetched, %q", f.tokens.Load(), f.last().authorization)
	}
}

func TestAccessTokenSingleFlight(t *testing.T) {
	f := newFake(t)
	f.tokenGate = make(chan struct{})
	p := newProvider(t, f)
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			if res := p.Send(t.Context(), beam.Notification{Title: "x"}, "reg"); !res.OK() {
				t.Errorf("result = %+v", res)
			}
		})
	}
	time.Sleep(50 * time.Millisecond)
	close(f.tokenGate)
	wg.Wait()
	if f.tokens.Load() != 1 {
		t.Errorf("fetched %d access tokens for 10 concurrent sends", f.tokens.Load())
	}
}

func TestUnauthorizedRefreshesOnce(t *testing.T) {
	f := newFake(t)
	p := newProvider(t, f)
	f.queue(reply(401, fcmError(401, "UNAUTHENTICATED", "", "")))
	res := p.Send(t.Context(), beam.Notification{Title: "x"}, "reg")
	if !res.OK() || f.tokens.Load() != 2 || f.last().authorization != "Bearer access-2" {
		t.Errorf("result %+v, %d tokens, %q", res, f.tokens.Load(), f.last().authorization)
	}
	f.queue(reply(401, fcmError(401, "UNAUTHENTICATED", "", "")), reply(401, fcmError(401, "UNAUTHENTICATED", "", "")))
	res = p.Send(t.Context(), beam.Notification{Title: "x"}, "reg")
	if res.Status != beam.Retryable || f.tokens.Load() != 3 {
		t.Errorf("result %+v, %d tokens", res, f.tokens.Load())
	}
}

func TestErrorMapping(t *testing.T) {
	f := newFake(t)
	p := newProvider(t, f)
	cases := []struct {
		name      string
		status    int
		body      string
		header    []string
		want      beam.Status
		reason    string
		wantAfter time.Duration
	}{
		{"unregistered", 404, fcmError(404, "NOT_FOUND", "UNREGISTERED", ""), nil, beam.Unregistered, "UNREGISTERED", 0},
		{"bad token", 400, fcmError(400, "INVALID_ARGUMENT", "INVALID_ARGUMENT", "message.token"), nil, beam.Unregistered, "INVALID_ARGUMENT", 0},
		{"bad payload", 400, fcmError(400, "INVALID_ARGUMENT", "INVALID_ARGUMENT", "message.android.ttl"), nil, beam.Failed, "INVALID_ARGUMENT", 0},
		{"unknown project", 404, fcmError(404, "NOT_FOUND", "", ""), nil, beam.Failed, "NOT_FOUND", 0},
		{"sender mismatch", 403, fcmError(403, "PERMISSION_DENIED", "SENDER_ID_MISMATCH", ""), nil, beam.Failed, "SENDER_ID_MISMATCH", 0},
		{"quota", 429, fcmError(429, "RESOURCE_EXHAUSTED", "QUOTA_EXCEEDED", ""), nil, beam.Retryable, "QUOTA_EXCEEDED", time.Minute},
		{"quota retry-after", 429, fcmError(429, "RESOURCE_EXHAUSTED", "QUOTA_EXCEEDED", ""), []string{"Retry-After", "90"}, beam.Retryable, "QUOTA_EXCEEDED", 90 * time.Second},
		{"quota retry-after zero", 429, fcmError(429, "RESOURCE_EXHAUSTED", "QUOTA_EXCEEDED", ""), []string{"Retry-After", "0"}, beam.Retryable, "QUOTA_EXCEEDED", 0},
		{"quota malformed retry-after", 429, fcmError(429, "RESOURCE_EXHAUSTED", "QUOTA_EXCEEDED", ""), []string{"Retry-After", "1.5"}, beam.Retryable, "QUOTA_EXCEEDED", time.Minute},
		{"unavailable", 503, fcmError(503, "UNAVAILABLE", "UNAVAILABLE", ""), []string{"Retry-After", "7"}, beam.Retryable, "UNAVAILABLE", 7 * time.Second},
		{"internal", 500, fcmError(500, "INTERNAL", "INTERNAL", ""), nil, beam.Retryable, "INTERNAL", 0},
		{"apns auth", 401, fcmError(401, "UNAUTHENTICATED", "THIRD_PARTY_AUTH_ERROR", ""), nil, beam.Failed, "THIRD_PARTY_AUTH_ERROR", 0},
		{"not json", 502, "<html>", nil, beam.Retryable, "", 0},
	}
	for _, c := range cases {
		f.queue(reply(c.status, c.body, c.header...))
		res := p.Send(t.Context(), beam.Notification{Title: "x"}, "reg")
		e, ok := res.Err.(*beam.Error)
		if res.Status != c.want || res.RetryAfter != c.wantAfter || !ok || e.Reason != c.reason || e.StatusCode != c.status || e.Provider != "fcm" {
			t.Errorf("%s: result = %+v (%v)", c.name, res, res.Err)
		}
	}
	if f.tokens.Load() != 1 {
		t.Errorf("THIRD_PARTY_AUTH_ERROR refreshed the access token")
	}
}

func TestTokenEndpointFailures(t *testing.T) {
	f := newFake(t)
	var status atomic.Int32
	f.tokenReply = func(w http.ResponseWriter) bool {
		w.WriteHeader(int(status.Load()))
		io.WriteString(w, `{"error":"invalid_grant","error_description":"Invalid JWT Signature."}`)
		return true
	}
	p := newProvider(t, f)
	status.Store(400)
	if res := p.Send(t.Context(), beam.Notification{}, "reg"); res.Status != beam.Failed || !strings.Contains(res.Err.Error(), "invalid_grant") {
		t.Errorf("rejected credentials: %+v", res)
	}
	status.Store(503)
	if res := p.Send(t.Context(), beam.Notification{}, "reg"); res.Status != beam.Retryable {
		t.Errorf("token endpoint outage: %+v", res)
	}
	if len(f.sends) != 0 {
		t.Errorf("%d sends without a token", len(f.sends))
	}
}

func TestLocalFailures(t *testing.T) {
	f := newFake(t)
	p := newProvider(t, f)
	if res := p.Send(t.Context(), beam.Notification{}, ""); res.Status != beam.Unregistered {
		t.Errorf("empty token: %+v", res)
	}
	if res := p.Send(t.Context(), beam.Notification{Body: "\xff"}, "reg"); res.Status != beam.Failed {
		t.Errorf("invalid UTF-8: %+v", res)
	}
	p.url = "http://[::1"
	if res := p.Send(t.Context(), beam.Notification{}, "reg"); res.Status != beam.Failed {
		t.Errorf("bad URL: %+v", res)
	}
	f.Close()
	q := newProvider(t, f)
	if res := q.Send(t.Context(), beam.Notification{}, "reg"); res.Status != beam.Retryable {
		t.Errorf("closed server: %+v", res)
	}
}

func TestSendTransportFailure(t *testing.T) {
	f := newFake(t)
	p := newProvider(t, f)
	p.Send(t.Context(), beam.Notification{}, "reg") // caches a token
	p.url = "http://127.0.0.1:1/v1/projects/x/messages:send"
	if res := p.Send(t.Context(), beam.Notification{}, "reg"); res.Status != beam.Retryable || res.Err == nil {
		t.Errorf("result = %+v", res)
	}
}

func TestSigningFailure(t *testing.T) {
	f := newFake(t)
	p := newProvider(t, f)
	tiny := &rsa.PrivateKey{N: bigInt(15), E: 65537, D: bigInt(1)}
	sa := serviceAccount{ClientEmail: "x"}
	p.tokens.Fetch = p.fetcher(sa, tiny, f.tokenURL)
	if res := p.Send(t.Context(), beam.Notification{}, "reg"); res.Status != beam.Failed {
		t.Errorf("result = %+v", res)
	}
}

func TestDefaults(t *testing.T) {
	creds := credentials(t, "http://insecure.example/token")
	p, err := New(Config{Credentials: creds})
	if err != nil {
		t.Fatal(err)
	}
	if p.url != Endpoint+"/v1/projects/chat-prod/messages:send" || p.tokenURL != TokenURL || p.client.Timeout != 30*time.Second || p.now == nil {
		t.Errorf("url %q token URL %q", p.url, p.tokenURL)
	}
}

func TestValidate(t *testing.T) {
	_, pemKey := testKey(t)
	doc := func(fields map[string]string) string {
		b, _ := json.Marshal(fields)
		return string(b)
	}
	cases := map[string]Config{
		"credentials: required":    {},
		"credentials: not JSON":    {Credentials: "{"},
		"credentials: wrong type":  {Credentials: doc(map[string]string{"type": "authorized_user"})},
		"credentials: no email":    {Credentials: doc(map[string]string{"private_key": pemKey})},
		"credentials: bad key":     {Credentials: doc(map[string]string{"client_email": "a@b", "private_key": "x"})},
		"project_id: missing":      {Credentials: doc(map[string]string{"client_email": "a@b", "private_key": pemKey})},
		"endpoint: not a URL":      {Credentials: credentials(t, ""), Endpoint: "fcm.googleapis.com"},
		"endpoint: unknown scheme": {Credentials: credentials(t, ""), Endpoint: "ftp://fcm.googleapis.com"},
	}
	for name, cfg := range cases {
		field, _, _ := strings.Cut(name, ":")
		err := cfg.Validate()
		if err == nil || !strings.Contains(err.Error(), field) || strings.Contains(err.Error(), "authorized_user") {
			t.Errorf("%s: Validate() = %v", name, err)
		}
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: New accepted it", name)
		}
	}
	ok := Config{Credentials: doc(map[string]string{"client_email": "a@b", "private_key": pemKey}), ProjectID: "p"}
	if err := ok.Validate(); err != nil {
		t.Errorf("explicit project: %v", err)
	}
}

func bigInt(n int64) *big.Int { return big.NewInt(n) }

func TestShortTTL(t *testing.T) {
	f := newFake(t)
	p := newProvider(t, f)
	p.Send(t.Context(), beam.Notification{Body: "b", TTL: time.Nanosecond}, "reg-token")
	data, _ := json.Marshal(f.last().body)
	if !strings.Contains(string(data), `"ttl":"1s"`) {
		t.Fatal(string(data))
	}
}
