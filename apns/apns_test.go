package apns

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	json "encoding/json/v2"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/luminyra/beam"
)

const deviceToken = "00fc13adff785122b4ad28809a3420982341241421348097878e577c991de8f0"

func newKey(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	return key, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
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

// request is what the fake APNs server saw.
type request struct {
	proto   int
	path    string
	header  http.Header
	payload map[string]any
	certs   int
}

// server is a fake APNs over HTTP/2 with TLS. respond writes the response
// for each request.
type server struct {
	*httptest.Server
	mu       sync.Mutex
	requests []request
	respond  func(w http.ResponseWriter, r *http.Request)
}

func newServer(t *testing.T, clientCert bool) *server {
	t.Helper()
	s := &server{}
	s.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		req := request{proto: r.ProtoMajor, path: r.URL.Path, header: r.Header.Clone()}
		if r.TLS != nil {
			req.certs = len(r.TLS.PeerCertificates)
		}
		if err := json.Unmarshal(body, &req.payload); err != nil {
			t.Errorf("payload %q: %v", body, err)
		}
		s.mu.Lock()
		s.requests = append(s.requests, req)
		respond := s.respond
		s.mu.Unlock()
		if respond != nil {
			respond(w, r)
			return
		}
		w.Header().Set("apns-id", "eabeae54-14a8-11e5-b60b-1697f925ec7b")
	}))
	s.EnableHTTP2 = true
	if clientCert {
		s.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	}
	s.StartTLS()
	t.Cleanup(s.Close)
	return s
}

func (s *server) last(t *testing.T) request {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.requests) == 0 {
		t.Fatal("no request")
	}
	return s.requests[len(s.requests)-1]
}

func (s *server) reply(status int, body string, header ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.respond = func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i+1 < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}
		w.Header().Set("apns-id", "id-1")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

func newProvider(t *testing.T, s *server, mutate ...func(*Config)) (*Provider, *ecdsa.PrivateKey, *clock) {
	t.Helper()
	key, pemKey := newKey(t)
	clk := &clock{now: time.Unix(1_765_000_000, 0)}
	cfg := Config{
		Topic: "com.example.chat", TeamID: "TEAM123456", KeyID: "KEY1234567", Key: pemKey,
		Endpoint: s.URL, Client: s.Client(), Now: clk.Now,
	}
	for _, m := range mutate {
		m(&cfg)
	}
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return p, key, clk
}

// verify checks the provider token in an authorization header and returns
// its iat claim.
func verify(t *testing.T, key *ecdsa.PrivateKey, authorization string) int64 {
	t.Helper()
	token, ok := strings.CutPrefix(authorization, "bearer ")
	if !ok {
		t.Fatalf("authorization = %q", authorization)
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("token %q", token)
	}
	var header struct{ Alg, Kid, Typ string }
	var claims map[string]any
	h, _ := base64.RawURLEncoding.DecodeString(parts[0])
	c, _ := base64.RawURLEncoding.DecodeString(parts[1])
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	if err := json.Unmarshal(h, &header, json.MatchCaseInsensitiveNames(true)); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(c, &claims); err != nil {
		t.Fatal(err)
	}
	if header.Alg != "ES256" || header.Kid != "KEY1234567" {
		t.Errorf("header = %+v", header)
	}
	if len(claims) != 2 || claims["iss"] != "TEAM123456" {
		t.Errorf("claims = %v, want only iss and iat", claims)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if len(sig) != 64 || !ecdsa.Verify(&key.PublicKey, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Error("provider token signature does not verify")
	}
	return int64(claims["iat"].(float64))
}

func TestSendAlert(t *testing.T) {
	s := newServer(t, false)
	p, key, clk := newProvider(t, s)
	n := beam.Notification{
		Title: "Ada", Body: "Lunch?", Badge: new(2), Sound: "default", Category: "MESSAGE",
		Thread: "c42", Collapse: "c42", TTL: time.Hour, MutableContent: true,
		Data: map[string]string{"conversation": "42"},
	}
	res := p.Send(t.Context(), n, deviceToken)
	if !res.OK() || res.Err != nil || res.ID != "eabeae54-14a8-11e5-b60b-1697f925ec7b" || res.Token != deviceToken {
		t.Fatalf("result = %+v", res)
	}
	req := s.last(t)
	if req.proto != 2 {
		t.Errorf("HTTP/%d, want HTTP/2", req.proto)
	}
	if req.path != "/3/device/"+deviceToken {
		t.Errorf("path = %q", req.path)
	}
	want := map[string]string{
		"apns-topic": "com.example.chat", "apns-push-type": "alert", "apns-priority": "10",
		"apns-collapse-id": "c42", "apns-expiration": "1765003600", "Content-Type": "application/json",
	}
	for k, v := range want {
		if got := req.header.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if iat := verify(t, key, req.header.Get("Authorization")); iat != clk.Now().Unix() {
		t.Errorf("iat = %d", iat)
	}
	got, _ := json.Marshal(req.payload, json.Deterministic(true))
	const wantPayload = `{"aps":{"alert":{"body":"Lunch?","title":"Ada"},"badge":2,"category":"MESSAGE","mutable-content":1,"sound":"default","thread-id":"c42"},"conversation":"42"}`
	if string(got) != wantPayload {
		t.Errorf("payload = %s\nwant      %s", got, wantPayload)
	}
}

func TestSendSilentAndPriorities(t *testing.T) {
	s := newServer(t, false)
	p, _, _ := newProvider(t, s)
	cases := []struct {
		n                  beam.Notification
		pushType, priority string
		expiration         string
	}{
		{beam.Notification{Silent: true, Priority: beam.High, Data: map[string]string{"sync": "1"}}, "background", "5", ""},
		{beam.Notification{Title: "t", Priority: beam.Normal, TTL: beam.NoStore}, "alert", "5", "0"},
		{beam.Notification{Body: "b"}, "alert", "10", ""},
	}
	for _, c := range cases {
		if res := p.Send(t.Context(), c.n, deviceToken); !res.OK() {
			t.Fatalf("result = %+v", res)
		}
		req := s.last(t)
		if req.header.Get("apns-push-type") != c.pushType || req.header.Get("apns-priority") != c.priority ||
			req.header.Get("apns-expiration") != c.expiration {
			t.Errorf("%+v: headers %v", c.n, req.header)
		}
		if _, ok := req.header["Apns-Collapse-Id"]; ok {
			t.Error("collapse id sent without a Collapse key")
		}
	}
	aps := s.last(t).payload["aps"].(map[string]any)
	if aps["alert"].(map[string]any)["body"] != "b" {
		t.Errorf("aps = %v", aps)
	}
	p.Send(t.Context(), cases[0].n, deviceToken)
	silent := s.last(t).payload
	if silent["aps"].(map[string]any)["content-available"] != float64(1) || silent["sync"] != "1" {
		t.Errorf("silent payload = %v", silent)
	}
}

func TestSendVoIP(t *testing.T) {
	s := newServer(t, false)
	p, _, _ := newProvider(t, s, func(c *Config) { c.Topic = "com.example.chat.voip"; c.PushType = VoIP })
	res := p.Send(t.Context(), beam.Notification{Data: map[string]string{"call": "7", "caller": "Ada"}}, deviceToken)
	if !res.OK() {
		t.Fatalf("result = %+v", res)
	}
	req := s.last(t)
	if req.header.Get("apns-push-type") != "voip" || req.header.Get("apns-topic") != "com.example.chat.voip" || req.header.Get("apns-priority") != "10" {
		t.Errorf("headers = %v", req.header)
	}
	if _, ok := req.payload["aps"]; ok || req.payload["call"] != "7" {
		t.Errorf("payload = %v", req.payload)
	}
	// VoIP payloads may be 5 KB.
	big := strings.Repeat("x", 4500)
	if res := p.Send(t.Context(), beam.Notification{Data: map[string]string{"blob": big}}, deviceToken); !res.OK() {
		t.Errorf("a 4.5 KB VoIP payload was refused: %+v", res)
	}
}

func TestProviderTokenRefresh(t *testing.T) {
	s := newServer(t, false)
	p, key, clk := newProvider(t, s)
	send := func() int64 {
		t.Helper()
		if res := p.Send(t.Context(), beam.Notification{Title: "x"}, deviceToken); !res.OK() {
			t.Fatalf("result = %+v", res)
		}
		return verify(t, key, s.last(t).header.Get("Authorization"))
	}
	first := send()
	clk.Add(49 * time.Minute)
	if iat := send(); iat != first {
		t.Errorf("token replaced after 49 minutes: iat %d, want %d", iat, first)
	}
	clk.Add(time.Minute)
	if iat := send(); iat != first+50*60 {
		t.Errorf("token not replaced after 50 minutes: iat %d", iat)
	}
}

func TestExpiredProviderToken(t *testing.T) {
	s := newServer(t, false)
	p, key, clk := newProvider(t, s)
	s.reply(403, `{"reason":"ExpiredProviderToken"}`)
	res := p.Send(t.Context(), beam.Notification{Title: "x"}, deviceToken)
	if res.Status != beam.Retryable {
		t.Fatalf("result = %+v", res)
	}
	first := verify(t, key, s.last(t).header.Get("Authorization"))
	// A token younger than 20 minutes is kept: replacing it would earn
	// TooManyProviderTokenUpdates.
	clk.Add(10 * time.Minute)
	p.Send(t.Context(), beam.Notification{Title: "x"}, deviceToken)
	if iat := verify(t, key, s.last(t).header.Get("Authorization")); iat != first {
		t.Errorf("token replaced after 10 minutes")
	}
	clk.Add(10 * time.Minute)
	p.Send(t.Context(), beam.Notification{Title: "x"}, deviceToken) // stale at 20 minutes: dropped
	s.reply(200, "")
	p.Send(t.Context(), beam.Notification{Title: "x"}, deviceToken)
	if iat := verify(t, key, s.last(t).header.Get("Authorization")); iat != first+20*60 {
		t.Errorf("stale token not replaced: iat %d, first %d", iat, first)
	}
}

func TestErrorMapping(t *testing.T) {
	s := newServer(t, false)
	p, _, _ := newProvider(t, s)
	cases := []struct {
		status     int
		reason     string
		want       beam.Status
		retryAfter string
		wantAfter  time.Duration
	}{
		{410, "Unregistered", beam.Unregistered, "", 0},
		{410, "ExpiredToken", beam.Unregistered, "", 0},
		{400, "BadDeviceToken", beam.Unregistered, "", 0},
		{400, "DeviceTokenNotForTopic", beam.Failed, "", 0},
		{400, "BadTopic", beam.Failed, "", 0},
		{403, "InvalidProviderToken", beam.Failed, "", 0},
		{413, "PayloadTooLarge", beam.Failed, "", 0},
		{429, "TooManyRequests", beam.Retryable, "", 0},
		{429, "TooManyProviderTokenUpdates", beam.Retryable, "", 0},
		{500, "InternalServerError", beam.Retryable, "", 0},
		{503, "ServiceUnavailable", beam.Retryable, "120", 2 * time.Minute},
		{503, "Shutdown", beam.Retryable, "", 0},
	}
	for _, c := range cases {
		var header []string
		if c.retryAfter != "" {
			header = []string{"Retry-After", c.retryAfter}
		}
		s.reply(c.status, `{"reason":"`+c.reason+`"}`, header...)
		res := p.Send(t.Context(), beam.Notification{Title: "x"}, deviceToken)
		e, ok := res.Err.(*beam.Error)
		if res.Status != c.want || res.RetryAfter != c.wantAfter || !ok || e.Reason != c.reason || e.StatusCode != c.status || e.Provider != "apns" || res.ID != "id-1" {
			t.Errorf("%d %s: result = %+v (%v)", c.status, c.reason, res, res.Err)
		}
	}
}

func TestLocalRejections(t *testing.T) {
	s := newServer(t, false)
	p, _, _ := newProvider(t, s)
	cases := []struct {
		name   string
		n      beam.Notification
		token  string
		want   beam.Status
		reason string
	}{
		{"empty token", beam.Notification{}, "", beam.Unregistered, "BadDeviceToken"},
		{"path in token", beam.Notification{}, "../x", beam.Unregistered, "BadDeviceToken"},
		{"too large", beam.Notification{Body: strings.Repeat("x", 4100)}, deviceToken, beam.Failed, "PayloadTooLarge"},
		{"collapse", beam.Notification{Collapse: strings.Repeat("c", 65)}, deviceToken, beam.Failed, "BadCollapseId"},
		{"aps key", beam.Notification{Data: map[string]string{"aps": "x"}}, deviceToken, beam.Failed, "InvalidPayload"},
		{"bad UTF-8", beam.Notification{Body: "\xff"}, deviceToken, beam.Failed, "InvalidPayload"},
	}
	for _, c := range cases {
		res := p.Send(t.Context(), c.n, c.token)
		e, _ := res.Err.(*beam.Error)
		if res.Status != c.want || e == nil || e.Reason != c.reason {
			t.Errorf("%s: result = %+v", c.name, res)
		}
	}
	if len(s.requests) != 0 {
		t.Errorf("%d requests reached APNs", len(s.requests))
	}
}

func TestTransportFailure(t *testing.T) {
	s := newServer(t, false)
	p, _, _ := newProvider(t, s)
	s.Close()
	if res := p.Send(t.Context(), beam.Notification{}, deviceToken); res.Status != beam.Retryable || res.Err == nil {
		t.Errorf("result = %+v", res)
	}
	p.endpoint = "http://[::1" // the request cannot be built
	if res := p.Send(t.Context(), beam.Notification{}, deviceToken); res.Status != beam.Failed {
		t.Errorf("result = %+v", res)
	}
}

func TestSigningFailure(t *testing.T) {
	s := newServer(t, false)
	p, _, _ := newProvider(t, s)
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader) // ES256 signs with P-256 alone
	if err != nil {
		t.Fatal(err)
	}
	p.key = key
	res := p.Send(t.Context(), beam.Notification{}, deviceToken)
	if e, _ := res.Err.(*beam.Error); res.Status != beam.Failed || e == nil || e.Reason != "InvalidProviderToken" {
		t.Errorf("result = %+v", res)
	}
}

func selfSigned(t *testing.T) tls.Certificate {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestCertificateAuth(t *testing.T) {
	s := newServer(t, true)
	cert := selfSigned(t)
	p, err := New(Config{Topic: "com.example.chat", Certificate: &cert, Endpoint: s.URL, Client: s.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if res := p.Send(t.Context(), beam.Notification{Title: "x"}, deviceToken); !res.OK() {
		t.Fatalf("result = %+v", res)
	}
	req := s.last(t)
	if req.certs != 1 || req.header.Get("Authorization") != "" || req.proto != 2 {
		t.Errorf("certs %d, authorization %q, HTTP/%d", req.certs, req.header.Get("Authorization"), req.proto)
	}
}

func TestNewClient(t *testing.T) {
	c, err := newClient(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	tr := c.Transport.(*http.Transport)
	if c.Timeout != 30*time.Second || !tr.Protocols.HTTP2() || tr.Protocols.HTTP1() {
		t.Errorf("default client: timeout %v, protocols %v", c.Timeout, tr.Protocols)
	}
	cert := selfSigned(t)
	c, err = newClient(nil, &cert)
	if err != nil || len(c.Transport.(*http.Transport).TLSClientConfig.Certificates) != 1 {
		t.Errorf("certificate client: %v", err)
	}
	if _, err := newClient(&http.Client{Transport: roundTripper(nil)}, &cert); err == nil {
		t.Error("a custom RoundTripper was accepted with a certificate")
	}
	base := &http.Client{}
	if c, _ := newClient(base, nil); c != base {
		t.Error("the configured client was not used")
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestEndpoints(t *testing.T) {
	_, pemKey := newKey(t)
	cfg := Config{Topic: "t", TeamID: "T", KeyID: "K", Key: pemKey}
	p, _ := New(cfg)
	if p.endpoint != Production || p.cfg.TokenRefresh != DefaultTokenRefresh || p.now == nil {
		t.Errorf("endpoint %q refresh %v", p.endpoint, p.cfg.TokenRefresh)
	}
	cfg.Development = true
	if p, _ := New(cfg); p.endpoint != Development {
		t.Errorf("endpoint %q", p.endpoint)
	}
	cfg.Endpoint = "https://apns.example/"
	if p, _ := New(cfg); p.endpoint != "https://apns.example" {
		t.Errorf("endpoint %q", p.endpoint)
	}
}

func TestValidate(t *testing.T) {
	_, pemKey := newKey(t)
	valid := Config{Topic: "t", TeamID: "T", KeyID: "K", Key: pemKey}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*Config){
		"topic":         func(c *Config) { c.Topic = "" },
		"team_id":       func(c *Config) { c.TeamID = "" },
		"key_id":        func(c *Config) { c.KeyID = "" },
		"key":           func(c *Config) { c.Key = "not a key" },
		"token_refresh": func(c *Config) { c.TokenRefresh = time.Hour },
		"endpoint":      func(c *Config) { c.Endpoint = "http://apns.example" },
	}
	for field, mutate := range cases {
		cfg := valid
		mutate(&cfg)
		err := cfg.Validate()
		if err == nil || !strings.Contains(err.Error(), field) {
			t.Errorf("%s: Validate() = %v", field, err)
		}
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: New accepted the configuration", field)
		}
	}
	cfg := valid
	cfg.TokenRefresh = 10 * time.Minute
	if cfg.Validate() == nil {
		t.Error("a 10-minute refresh was accepted")
	}
	cert := selfSigned(t)
	if err := (Config{Topic: "t", Certificate: &cert}).Validate(); err != nil {
		t.Errorf("certificate configuration: %v", err)
	}
	if _, err := New(Config{Topic: "t", Certificate: &cert, Client: &http.Client{Transport: roundTripper(nil)}}); err == nil {
		t.Error("New accepted a custom RoundTripper with a certificate")
	}
}

func TestImplicitTransport(t *testing.T) {
	base := &http.Client{Timeout: 5 * time.Second}
	cert := selfSigned(t)
	c, err := newClient(base, &cert)
	if err != nil || base.Transport != nil || c.Transport == http.DefaultTransport || c.Timeout != base.Timeout || len(c.Transport.(*http.Transport).TLSClientConfig.Certificates) != 1 {
		t.Fatal(err)
	}
}
