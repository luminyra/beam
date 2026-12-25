// Package fcm sends notifications to Android devices, and to any other
// Firebase client, through the Firebase Cloud Messaging HTTP v1 API.
//
// A Provider authenticates as a Google service account: it signs an RS256
// JWT assertion with the account's private key, exchanges it for an OAuth
// 2.0 access token, and caches that token until shortly before it expires.
// It implements [beam.Sender].
//
// A visible notification becomes a notification block plus Android options
// (priority, ttl, collapse_key, channel_id, tag, click_action,
// notification_count); a silent one becomes a data-only message. An apns
// block carries the Apple fields for iOS apps registered with Firebase.
//
// Responses map to statuses as follows: UNREGISTERED, and INVALID_ARGUMENT
// naming the token field, are beam.Unregistered; 429, 5xx and 401 are
// beam.Retryable, after one immediate retry with a new access token for
// 401; everything else, including SENDER_ID_MISMATCH and a 404 without
// UNREGISTERED, is beam.Failed.
//
// Google's documentation:
//   - https://firebase.google.com/docs/cloud-messaging/send/v1-api
//   - https://firebase.google.com/docs/reference/fcm/rest/v1/projects.messages
//   - https://firebase.google.com/docs/reference/fcm/rest/v1/ErrorCode
//   - https://developers.google.com/identity/protocols/oauth2/service-account
package fcm

import (
	"bytes"
	"context"
	"crypto/rsa"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/luminyra/beam"
	"github.com/luminyra/beam/internal/jws"
	"github.com/luminyra/beam/internal/token"
	"github.com/luminyra/beam/internal/wire"
	"github.com/luminyra/veto"
)

// Endpoint is the FCM API server.
const Endpoint = "https://fcm.googleapis.com"

// Scope is the OAuth 2.0 scope that authorizes sending messages.
const Scope = "https://www.googleapis.com/auth/firebase.messaging"

// TokenURL is Google's OAuth 2.0 token endpoint, used when the credentials
// name none.
const TokenURL = "https://oauth2.googleapis.com/token"

const (
	// maxTTL is the longest Android TTL FCM accepts, and its default.
	maxTTL = 4 * 7 * 24 * time.Hour
	// quotaRetry is the minimum initial delay Google asks for after
	// QUOTA_EXCEEDED.
	quotaRetry = time.Minute
	// assertionLifetime is the longest a JWT assertion may last.
	assertionLifetime = time.Hour
	// refreshEarly replaces an access token this long before it expires.
	refreshEarly = 5 * time.Minute
)

// Config configures a Provider. Its tags let github.com/luminyra/conf and
// TOML decoders fill it; Client and Now are set in code.
type Config struct {
	// Credentials is the content of the service account key file that the
	// Firebase console downloads, a JSON document with client_email and
	// private_key. The account needs the Firebase Cloud Messaging API Admin
	// role.
	Credentials string `toml:"credentials" json:"credentials" env:"CREDENTIALS" required:"true" secret:"true" usage:"service account key JSON"`
	// ProjectID is the Firebase project to send through. Empty uses the
	// project_id of the credentials.
	ProjectID string `toml:"project_id" json:"project_id" env:"PROJECT_ID" usage:"Firebase project ID; empty uses the credentials'"`
	// Channel is the default Android notification channel, overridden by
	// Notification.Channel. Empty uses the app's default channel.
	Channel string `toml:"channel" json:"channel" env:"CHANNEL" usage:"default Android notification channel"`
	// ValidateOnly asks FCM to check messages without delivering them.
	ValidateOnly bool `toml:"validate_only" json:"validate_only" env:"VALIDATE_ONLY" usage:"validate messages without sending them"`
	// Endpoint overrides the FCM server URL, for tests and proxies.
	Endpoint string `toml:"endpoint" json:"endpoint" env:"ENDPOINT" usage:"FCM server URL; empty uses fcm.googleapis.com"`

	// Client sends the requests. Nil selects a client with a 30-second
	// timeout.
	Client *http.Client `toml:"-" json:"-"`
	// Now supplies the time. Nil uses time.Now.
	Now func() time.Time `toml:"-" json:"-"`
}

// serviceAccount holds the fields of a service account key file that a
// provider uses.
type serviceAccount struct {
	Type         string `json:"type"`
	ProjectID    string `json:"project_id"`
	PrivateKeyID string `json:"private_key_id"`
	PrivateKey   string `json:"private_key"`
	ClientEmail  string `json:"client_email"`
	TokenURI     string `json:"token_uri"`
}

func parseCredentials(s string) (serviceAccount, *rsa.PrivateKey, error) {
	var sa serviceAccount
	if err := json.Unmarshal([]byte(s), &sa); err != nil {
		return sa, nil, errors.New("must be a service account key JSON document")
	}
	if sa.Type != "" && sa.Type != "service_account" {
		return sa, nil, errors.New("type is not service_account") // without the value: it is in the credentials.
	}
	if sa.ClientEmail == "" {
		return sa, nil, errors.New("client_email is missing")
	}
	key, err := jws.ParseRSAKey([]byte(sa.PrivateKey))
	if err != nil {
		return sa, nil, errors.New("private_key must be a PEM-encoded RSA key")
	}
	return sa, key, nil
}

// Validate reports every malformed setting. New applies the same checks.
func (cfg Config) Validate() error {
	sa, _, credErr := parseCredentials(cfg.Credentials)
	return veto.All(
		veto.Field("credentials", cfg.Credentials, veto.Required, func(string) error {
			if credErr != nil {
				return veto.Fail("INVALID_CREDENTIALS", credErr.Error())
			}
			return nil
		}),
		veto.When(credErr == nil && sa.ProjectID == "", veto.Field("project_id", cfg.ProjectID, veto.Required)),
		veto.Field("endpoint", cfg.Endpoint, func(s string) error {
			if u, err := url.Parse(s); s != "" && (err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http")) {
				return veto.Fail("INVALID_URL", "must be an absolute URL")
			}
			return nil
		}),
	)
}

// Provider sends notifications through FCM. It is safe for concurrent use.
type Provider struct {
	cfg      Config
	url      string
	tokenURL string
	client   *http.Client
	now      func() time.Time
	tokens   token.Cache
}

// New validates cfg and returns a Provider. It does not contact Google
// until the first Send.
func New(cfg Config) (*Provider, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("fcm: invalid configuration: %w", err)
	}
	sa, key, _ := parseCredentials(cfg.Credentials)
	if cfg.ProjectID == "" {
		cfg.ProjectID = sa.ProjectID
	}
	endpoint := strings.TrimSuffix(cfg.Endpoint, "/")
	if endpoint == "" {
		endpoint = Endpoint
	}
	tokenURL := sa.TokenURI
	if !secureURL(tokenURL) {
		tokenURL = TokenURL
	}
	p := &Provider{
		cfg:      cfg,
		url:      endpoint + "/v1/projects/" + url.PathEscape(cfg.ProjectID) + "/messages:send",
		tokenURL: tokenURL,
		client:   cfg.Client,
		now:      cfg.Now,
	}
	if p.client == nil {
		p.client = &http.Client{Timeout: 30 * time.Second}
	}
	if p.now == nil {
		p.now = time.Now
	}
	p.tokens = token.Cache{Early: refreshEarly, Now: p.now, Fetch: p.fetcher(sa, key, tokenURL)}
	return p, nil
}

// secureURL reports whether s is an https URL, or an http URL on a
// loopback address, such as a local emulator.
func secureURL(s string) bool {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	ip, _ := netip.ParseAddr(u.Hostname())
	return u.Scheme == "http" && (u.Hostname() == "localhost" || ip.IsLoopback())
}

// fetcher returns a function that exchanges a signed JWT assertion for an
// access token.
func (p *Provider) fetcher(sa serviceAccount, key *rsa.PrivateKey, tokenURL string) func(context.Context) (token.Token, error) {
	return func(ctx context.Context) (token.Token, error) {
		now := p.now()
		header := struct {
			Alg string `json:"alg"`
			Typ string `json:"typ"`
			Kid string `json:"kid,omitempty"`
		}{"RS256", "JWT", sa.PrivateKeyID}
		claims := struct {
			Iss   string `json:"iss"`
			Scope string `json:"scope"`
			Aud   string `json:"aud"`
			Iat   int64  `json:"iat"`
			Exp   int64  `json:"exp"`
		}{sa.ClientEmail, Scope, tokenURL, now.Unix(), now.Add(assertionLifetime).Unix()}
		assertion, err := jws.Sign(key, header, claims)
		if err != nil {
			return token.Token{}, &token.Error{Err: err}
		}
		return token.Post(ctx, p.client, tokenURL, url.Values{
			"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
			"assertion":  {assertion},
		}, now)
	}
}

// Send posts n to the registration token. See the package documentation
// for how the notification is translated and the responses classified.
func (p *Provider) Send(ctx context.Context, n beam.Notification, token string) beam.Result {
	if token == "" {
		return wire.Result(token, beam.Unregistered, &beam.Error{Provider: "fcm", Reason: "INVALID_ARGUMENT", Message: "empty registration token"})
	}
	body, err := json.Marshal(request{Message: p.message(n, token), ValidateOnly: p.cfg.ValidateOnly})
	if err != nil {
		return wire.Result(token, beam.Failed, &beam.Error{Provider: "fcm", Reason: "INVALID_ARGUMENT", Message: err.Error()})
	}
	res, unauthorized := p.post(ctx, body, token)
	if unauthorized != "" {
		// A revoked or expired access token: fetch a new one and try once
		// more.
		p.tokens.Invalidate(unauthorized)
		res, _ = p.post(ctx, body, token)
	}
	return res
}

// post sends one request. When FCM rejects the access token, it returns
// the token as unauthorized.
func (p *Provider) post(ctx context.Context, body []byte, tok string) (res beam.Result, unauthorized string) {
	bearer, err := p.tokens.Get(ctx)
	if err != nil {
		return wire.Transport(tok, err), ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url, bytes.NewReader(body))
	if err != nil {
		return wire.Result(tok, beam.Failed, &beam.Error{Provider: "fcm", Reason: "INVALID_ARGUMENT", Message: err.Error()}), ""
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := p.client.Do(req)
	if err != nil {
		return wire.Transport(tok, err), ""
	}
	respBody := wire.ReadBody(resp)
	if resp.StatusCode == http.StatusOK {
		var ok struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(respBody, &ok)
		return beam.Result{Token: tok, Status: beam.Sent, ID: ok.Name}, ""
	}
	var reply errorReply
	_ = json.Unmarshal(respBody, &reply)
	e := &beam.Error{Provider: "fcm", StatusCode: resp.StatusCode, Reason: reply.reason(), Message: reply.Error.Message}
	res = beam.Result{Token: tok, Status: classify(resp.StatusCode, &reply), Err: e}
	if res.Status == beam.Retryable {
		var given bool
		res.RetryAfter, given = wire.RetryAfter(resp.Header, p.now())
		if !given && e.Reason == "QUOTA_EXCEEDED" {
			res.RetryAfter = quotaRetry
		}
	}
	if resp.StatusCode == http.StatusUnauthorized && e.Reason != "THIRD_PARTY_AUTH_ERROR" {
		return res, bearer
	}
	return res, ""
}

// errorReply is a google.rpc.Status error response.
type errorReply struct {
	Error struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
		Details []struct {
			Type            string `json:"@type"`
			ErrorCode       string `json:"errorCode"`
			FieldViolations []struct {
				Field string `json:"field"`
			} `json:"fieldViolations"`
		} `json:"details"`
	} `json:"error"`
}

// reason returns the FCM error code from the details, or else the
// canonical status, such as "UNAUTHENTICATED".
func (r *errorReply) reason() string {
	for _, d := range r.Error.Details {
		if d.ErrorCode != "" {
			return d.ErrorCode
		}
	}
	return r.Error.Status
}

// badToken reports whether a BadRequest detail blames the target token.
func (r *errorReply) badToken() bool {
	for _, d := range r.Error.Details {
		for _, v := range d.FieldViolations {
			if v.Field == "message.token" || v.Field == "message.fid" {
				return true
			}
		}
	}
	return false
}

// classify maps an FCM error response to a status, following the
// ErrorCode reference.
func classify(code int, r *errorReply) beam.Status {
	reason := r.reason()
	switch {
	case reason == "UNREGISTERED":
		// HTTP 404: the app instance was unregistered or the token expired.
		// A 404 without this code, such as for a project that does not
		// exist, is Failed, so a misconfiguration cannot prune every token.
		return beam.Unregistered
	case reason == "INVALID_ARGUMENT" && r.badToken():
		// "The registration token is not a valid FCM registration token".
		return beam.Unregistered
	case code == http.StatusTooManyRequests, code == http.StatusServiceUnavailable,
		code >= 500, code == http.StatusUnauthorized && reason != "THIRD_PARTY_AUTH_ERROR":
		// QUOTA_EXCEEDED, UNAVAILABLE, INTERNAL, or an access token that
		// expired in flight.
		return beam.Retryable
	}
	// SENDER_ID_MISMATCH is Failed, not Unregistered: credentials for the
	// wrong project would otherwise prune every token.
	return beam.Failed
}

type request struct {
	Message      message `json:"message"`
	ValidateOnly bool    `json:"validate_only,omitzero"`
}

type message struct {
	Token        string            `json:"token"`
	Notification *notification     `json:"notification,omitzero"`
	Data         map[string]string `json:"data,omitempty"`
	Android      android           `json:"android"`
	APNs         *apnsConfig       `json:"apns,omitzero"`
}

type notification struct {
	Title string `json:"title,omitempty"`
	Body  string `json:"body,omitempty"`
}

type android struct {
	CollapseKey  string               `json:"collapse_key,omitempty"`
	Priority     string               `json:"priority"`
	TTL          string               `json:"ttl,omitempty"`
	Notification *androidNotification `json:"notification,omitzero"`
}

type androidNotification struct {
	ChannelID         string `json:"channel_id,omitempty"`
	Sound             string `json:"sound,omitempty"`
	Tag               string `json:"tag,omitempty"`
	ClickAction       string `json:"click_action,omitempty"`
	NotificationCount *int   `json:"notification_count,omitzero"`
}

type apnsConfig struct {
	Headers map[string]string `json:"headers,omitempty"`
	Payload map[string]any    `json:"payload,omitempty"`
}

// message translates n. Visible notifications carry a notification block
// and Android display options; silent ones are data-only messages, which
// the app handles itself. An apns block passes the Apple-specific fields
// through for iOS clients registered with Firebase.
func (p *Provider) message(n beam.Notification, tok string) message {
	m := message{Token: tok, Data: n.Data}
	m.Android.Priority = "HIGH"
	if n.DeliveryPriority() == beam.Normal {
		m.Android.Priority = "NORMAL"
	}
	m.Android.CollapseKey = n.Collapse
	switch {
	case n.TTL < 0:
		m.Android.TTL = "0s"
	case n.TTL > 0:
		m.Android.TTL = strconv.FormatInt(int64(1+(min(n.TTL, maxTTL)-1)/time.Second), 10) + "s"
	}
	aps := map[string]any{}
	if n.Silent {
		aps["content-available"] = 1
	} else {
		if n.Title != "" || n.Body != "" {
			m.Notification = &notification{Title: n.Title, Body: n.Body}
		}
		an := androidNotification{ChannelID: n.Channel, Sound: n.Sound, Tag: n.Collapse, ClickAction: n.Category, NotificationCount: n.Badge}
		if an.ChannelID == "" {
			an.ChannelID = p.cfg.Channel
		}
		if an != (androidNotification{}) {
			m.Android.Notification = &an
		}
	}
	if n.Badge != nil {
		aps["badge"] = *n.Badge
	}
	if n.Sound != "" {
		aps["sound"] = n.Sound
	}
	if n.Thread != "" {
		aps["thread-id"] = n.Thread
	}
	if n.Category != "" {
		aps["category"] = n.Category
	}
	if n.MutableContent {
		aps["mutable-content"] = 1
	}
	if len(aps) > 0 || n.Silent {
		m.APNs = &apnsConfig{Payload: map[string]any{"aps": aps}}
		if n.Silent {
			// iOS accepts data-only messages only at priority 5.
			m.APNs.Headers = map[string]string{"apns-priority": "5", "apns-push-type": "background"}
		}
	}
	return m
}
