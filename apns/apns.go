// Package apns sends notifications to iOS, iPadOS and macOS devices through
// the Apple Push Notification service HTTP/2 provider API.
//
// A Provider authenticates with a provider token signed by an APNs .p8 key,
// or with a TLS client certificate. It implements [beam.Sender].
//
// Visible notifications use push type alert and priority 10 (5 for
// beam.Normal); silent ones use background and priority 5. The payload is an
// aps dictionary (alert, badge, sound, thread-id, category,
// content-available, mutable-content) with Data as top-level keys.
// Notification.TTL becomes apns-expiration and Collapse apns-collapse-id.
//
// Responses map to statuses as follows: 410 (Unregistered, ExpiredToken) and
// 400 BadDeviceToken are beam.Unregistered; 429, 5xx and 403
// ExpiredProviderToken are beam.Retryable; everything else is beam.Failed.
// BadDeviceToken is also what a token from the other environment gets, so
// set Config.Development correctly.
//
// Apple's documentation:
//   - https://developer.apple.com/documentation/usernotifications/sending-notification-requests-to-apns
//   - https://developer.apple.com/documentation/usernotifications/establishing-a-token-based-connection-to-apns
//   - https://developer.apple.com/documentation/usernotifications/handling-notification-responses-from-apns
package apns

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/luminyra/beam"
	"github.com/luminyra/beam/internal/jws"
	"github.com/luminyra/beam/internal/wire"
	"github.com/luminyra/veto"
)

// The APNs servers. Both also listen on port 2197 for networks that block
// other HTTPS traffic.
const (
	Production  = "https://api.push.apple.com"
	Development = "https://api.sandbox.push.apple.com"
)

// PushType is the apns-push-type header. It must match the payload, and
// most types require a topic suffix: voip pushes go to "<bundle ID>.voip".
type PushType string

// The push types beam's payloads are built for. Others, such as
// "liveactivity" or "location", can be set as Config.PushType too.
const (
	// Alert shows an alert, plays a sound or sets the badge.
	Alert PushType = "alert"
	// Background wakes the app without user interaction. APNs requires
	// priority 5 for it.
	Background PushType = "background"
	// VoIP announces an incoming call to a PushKit token. The topic is the
	// bundle ID with ".voip" appended, and the payload may be 5 KB.
	VoIP PushType = "voip"
)

// Payload limits from "Sending notification requests to APNs".
const (
	maxPayload     = 4096
	maxVoIPPayload = 5120
	maxCollapseID  = 64
)

// Provider token lifetime: Apple rejects a token older than one hour with
// ExpiredProviderToken and answers TooManyProviderTokenUpdates when a token
// is replaced more often than every 20 minutes.
const (
	DefaultTokenRefresh = 50 * time.Minute
	minTokenRefresh     = 20 * time.Minute
	maxTokenAge         = time.Hour
)

// Config configures a Provider. Set Key, KeyID and TeamID for token-based
// authentication, or Certificate for certificate-based authentication. Its
// tags let github.com/luminyra/conf and TOML decoders fill it; Certificate,
// Client and Now are set in code.
type Config struct {
	// Topic is the app's bundle ID, with the suffix its push type needs,
	// such as "com.example.chat" or "com.example.chat.voip".
	Topic string `toml:"topic" json:"topic" env:"TOPIC" required:"true" usage:"bundle ID, with a suffix such as .voip for PushKit"`
	// TeamID is the 10-character Apple Developer team ID, the iss claim.
	TeamID string `toml:"team_id" json:"team_id" env:"TEAM_ID" usage:"Apple Developer team ID"`
	// KeyID is the 10-character ID of the APNs key, the kid header.
	KeyID string `toml:"key_id" json:"key_id" env:"KEY_ID" usage:"APNs key ID"`
	// Key is the content of the .p8 file: a PEM-encoded PKCS #8 P-256 key.
	Key string `toml:"key" json:"key" env:"KEY" secret:"true" usage:"PEM content of the APNs .p8 key"`
	// Development sends to the sandbox server, for apps signed with a
	// development provisioning profile. A token from one environment is a
	// BadDeviceToken in the other, which beam reports as Unregistered.
	Development bool `toml:"development" json:"development" env:"DEVELOPMENT" usage:"use the APNs sandbox"`
	// PushType overrides the push type, for example VoIP for a provider
	// that sends to PushKit tokens. Empty selects Background for silent
	// notifications and Alert for the others.
	PushType PushType `toml:"push_type" json:"push_type" env:"PUSH_TYPE" usage:"apns-push-type; empty chooses alert or background"`
	// TokenRefresh is how often the provider token is replaced, between 20
	// and 59 minutes. Zero means DefaultTokenRefresh.
	TokenRefresh time.Duration `toml:"token_refresh" json:"token_refresh" env:"TOKEN_REFRESH" usage:"provider token lifetime, 20m to 59m"`
	// Endpoint overrides the server URL, for tests and proxies.
	Endpoint string `toml:"endpoint" json:"endpoint" env:"ENDPOINT" usage:"server URL; empty selects production or the sandbox"`

	// Certificate authenticates with a TLS client certificate instead of a
	// provider token. A certificate is tied to one app and environment and
	// supports fewer push types than a token.
	Certificate *tls.Certificate `toml:"-" json:"-"`
	// Client sends the requests. Nil selects a client that speaks only
	// HTTP/2, with a 30-second timeout. When Certificate is also set, the
	// client's *http.Transport is cloned to present it.
	Client *http.Client `toml:"-" json:"-"`
	// Now supplies the time. Nil uses time.Now.
	Now func() time.Time `toml:"-" json:"-"`
}

// Validate reports every malformed setting. New applies the same checks.
func (cfg Config) Validate() error {
	token := cfg.Certificate == nil
	return veto.All(
		veto.Field("topic", cfg.Topic, veto.Required),
		veto.When(token, veto.Field("team_id", cfg.TeamID, veto.Required)),
		veto.When(token, veto.Field("key_id", cfg.KeyID, veto.Required)),
		veto.When(token, veto.Field("key", cfg.Key, veto.Required, func(key string) error {
			if _, err := jws.ParseECKey([]byte(key)); key != "" && err != nil {
				return veto.Fail("INVALID_KEY", "must be the PEM content of an APNs .p8 key")
			}
			return nil
		})),
		veto.Field("token_refresh", cfg.TokenRefresh, func(d time.Duration) error {
			if d != 0 && (d < minTokenRefresh || d >= maxTokenAge) {
				return veto.Fail("INVALID_REFRESH", "must be at least 20m and less than 1h")
			}
			return nil
		}),
		veto.Field("endpoint", cfg.Endpoint, func(s string) error {
			if u, err := url.Parse(s); s != "" && (err != nil || u.Scheme != "https" || u.Host == "") {
				return veto.Fail("INVALID_URL", "must be an https URL")
			}
			return nil
		}),
	)
}

// Provider sends notifications through APNs. It is safe for concurrent use
// and keeps its HTTP/2 connections open between sends, as Apple asks.
type Provider struct {
	cfg      Config
	endpoint string
	client   *http.Client
	key      *ecdsa.PrivateKey // nil with certificate authentication
	now      func() time.Time

	mu     sync.Mutex
	bearer string
	issued time.Time
}

// New validates cfg and returns a Provider.
func New(cfg Config) (*Provider, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("apns: invalid configuration: %w", err)
	}
	p := &Provider{cfg: cfg, endpoint: cfg.Endpoint, now: cfg.Now}
	if p.endpoint == "" {
		p.endpoint = Production
		if cfg.Development {
			p.endpoint = Development
		}
	}
	p.endpoint = strings.TrimSuffix(p.endpoint, "/")
	if p.now == nil {
		p.now = time.Now
	}
	if p.cfg.TokenRefresh == 0 {
		p.cfg.TokenRefresh = DefaultTokenRefresh
	}
	if cfg.Certificate == nil {
		p.key, _ = jws.ParseECKey([]byte(cfg.Key))
	}
	client, err := newClient(cfg.Client, cfg.Certificate)
	if err != nil {
		return nil, err
	}
	p.client = client
	return p, nil
}

func newClient(base *http.Client, cert *tls.Certificate) (*http.Client, error) {
	if base != nil && cert == nil {
		return base, nil
	}
	var client http.Client
	var transport *http.Transport
	if base != nil {
		client = *base
	} else {
		client.Timeout = 30 * time.Second
	}
	if base != nil && base.Transport != nil {
		t, ok := base.Transport.(*http.Transport)
		if !ok {
			return nil, errors.New("apns: a Client used with Certificate needs an *http.Transport")
		}
		transport = t.Clone()
	} else {
		t, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			return nil, errors.New("apns: default transport must be an *http.Transport")
		}
		transport = t.Clone()
		// APNs speaks only HTTP/2; fail rather than fall back to HTTP/1.1.
		transport.Protocols = new(http.Protocols)
		transport.Protocols.SetHTTP2(true)
	}
	if cert != nil {
		if transport.TLSClientConfig == nil {
			transport.TLSClientConfig = &tls.Config{}
		}
		transport.TLSClientConfig.MinVersion = max(transport.TLSClientConfig.MinVersion, tls.VersionTLS12)
		transport.TLSClientConfig.Certificates = []tls.Certificate{*cert}
	}
	client.Transport = transport
	return &client, nil
}

// providerToken returns the cached provider token, signing a new one when
// it is TokenRefresh old.
func (p *Provider) providerToken() (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	if p.bearer != "" && now.Sub(p.issued) < p.cfg.TokenRefresh {
		return p.bearer, nil
	}
	header := struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}{"ES256", p.cfg.KeyID}
	claims := struct {
		Iss string `json:"iss"`
		Iat int64  `json:"iat"`
	}{p.cfg.TeamID, now.Unix()}
	signed, err := jws.Sign(p.key, header, claims)
	if err != nil {
		return "", fmt.Errorf("apns: sign provider token: %w", err)
	}
	p.bearer, p.issued = signed, now
	return signed, nil
}

// expire drops a provider token that APNs called stale, unless it is less
// than 20 minutes old: replacing it sooner earns TooManyProviderTokenUpdates.
func (p *Provider) expire(bearer string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.bearer == bearer && p.now().Sub(p.issued) >= minTokenRefresh {
		p.bearer = ""
	}
}

// Send posts n to the device token. See the package documentation for how
// the notification is translated and the responses classified.
func (p *Provider) Send(ctx context.Context, n beam.Notification, token string) beam.Result {
	if token == "" || strings.ContainsAny(token, "/?#% ") {
		return wire.Result(token, beam.Unregistered, &beam.Error{Provider: "apns", Reason: "BadDeviceToken", Message: "malformed device token"})
	}
	pushType := p.pushType(n)
	body, err := payload(n, pushType)
	if err != nil {
		return wire.Result(token, beam.Failed, &beam.Error{Provider: "apns", Reason: "InvalidPayload", Message: err.Error()})
	}
	limit := maxPayload
	if pushType == VoIP {
		limit = maxVoIPPayload
	}
	if len(body) > limit {
		return wire.Result(token, beam.Failed, &beam.Error{Provider: "apns", StatusCode: http.StatusRequestEntityTooLarge, Reason: "PayloadTooLarge",
			Message: fmt.Sprintf("payload is %d bytes, more than the %d allowed", len(body), limit)})
	}
	if len(n.Collapse) > maxCollapseID {
		return wire.Result(token, beam.Failed, &beam.Error{Provider: "apns", Reason: "BadCollapseId", Message: "collapse key exceeds 64 bytes"})
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint+"/3/device/"+token, bytes.NewReader(body))
	if err != nil {
		return wire.Result(token, beam.Failed, &beam.Error{Provider: "apns", Reason: "InvalidRequest", Message: err.Error()})
	}
	h := req.Header
	h.Set("Content-Type", "application/json")
	h.Set("apns-topic", p.cfg.Topic)
	h.Set("apns-push-type", string(pushType))
	h.Set("apns-priority", p.priority(n, pushType))
	switch {
	case n.TTL < 0:
		h.Set("apns-expiration", "0") // deliver once, do not store
	case n.TTL > 0:
		h.Set("apns-expiration", strconv.FormatInt(p.now().Add(n.TTL).Unix(), 10))
	}
	if n.Collapse != "" {
		h.Set("apns-collapse-id", n.Collapse)
	}
	var bearer string
	if p.key != nil {
		if bearer, err = p.providerToken(); err != nil {
			return wire.Result(token, beam.Failed, &beam.Error{Provider: "apns", Reason: "InvalidProviderToken", Message: err.Error()})
		}
		h.Set("Authorization", "bearer "+bearer)
	}

	resp, err := p.client.Do(req)
	if err != nil {
		return wire.Transport(token, err)
	}
	respBody := wire.ReadBody(resp)
	res := beam.Result{Token: token, ID: resp.Header.Get("apns-id")}
	if resp.StatusCode == http.StatusOK {
		res.Status = beam.Sent
		return res
	}
	var reply struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(respBody, &reply)
	res.Err = &beam.Error{Provider: "apns", StatusCode: resp.StatusCode, Reason: reply.Reason}
	res.Status = classify(resp.StatusCode, reply.Reason)
	if res.Status == beam.Retryable {
		res.RetryAfter, _ = wire.RetryAfter(resp.Header, p.now())
	}
	if reply.Reason == "ExpiredProviderToken" && bearer != "" {
		p.expire(bearer)
	}
	return res
}

// classify maps an APNs error response to a status, following the table
// in "Handling notification responses from APNs".
func classify(code int, reason string) beam.Status {
	switch {
	case code == http.StatusGone, reason == "BadDeviceToken":
		// 410 Unregistered or ExpiredToken: the token is inactive for the
		// topic. BadDeviceToken is also what a token from the other
		// environment gets.
		return beam.Unregistered
	case reason == "ExpiredProviderToken":
		// The token is replaced for the next attempt.
		return beam.Retryable
	case code == http.StatusTooManyRequests:
		// TooManyRequests to one device, or TooManyProviderTokenUpdates.
		return beam.Retryable
	case code >= 500:
		// Apple suggests retrying 5xx responses after 15 minutes, with
		// backoff; beam leaves the schedule to the caller.
		return beam.Retryable
	}
	return beam.Failed
}

func (p *Provider) pushType(n beam.Notification) PushType {
	switch {
	case p.cfg.PushType != "":
		return p.cfg.PushType
	case n.Silent:
		return Background
	}
	return Alert
}

func (p *Provider) priority(n beam.Notification, t PushType) string {
	if t == Background || n.DeliveryPriority() == beam.Normal {
		// Priority 10 is an error for background pushes.
		return "5"
	}
	return "10"
}

type alert struct {
	Title string `json:"title,omitempty"`
	Body  string `json:"body,omitempty"`
}

type aps struct {
	Alert            *alert `json:"alert,omitempty"`
	Badge            *int   `json:"badge,omitempty"`
	Sound            string `json:"sound,omitempty"`
	ThreadID         string `json:"thread-id,omitempty"`
	Category         string `json:"category,omitempty"`
	ContentAvailable int    `json:"content-available,omitzero"`
	MutableContent   int    `json:"mutable-content,omitzero"`
}

// payload builds the JSON body: an aps dictionary and the custom data as
// top-level keys.
func payload(n beam.Notification, t PushType) ([]byte, error) {
	if _, ok := n.Data["aps"]; ok {
		return nil, errors.New(`data must not contain the key "aps"`)
	}
	a := aps{Badge: n.Badge, Sound: n.Sound, ThreadID: n.Thread, Category: n.Category}
	if n.Silent {
		a.ContentAvailable = 1
	} else if n.Title != "" || n.Body != "" {
		a.Alert = &alert{Title: n.Title, Body: n.Body}
	}
	if n.MutableContent {
		a.MutableContent = 1
	}
	doc := make(map[string]any, len(n.Data)+1)
	for k, v := range n.Data {
		doc[k] = v
	}
	if a != (aps{}) || t != VoIP {
		doc["aps"] = a
	}
	return json.Marshal(doc, json.Deterministic(true))
}
