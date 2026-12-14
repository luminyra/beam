// Package wns sends notifications to Windows apps through the Windows Push
// Notification Services. The device token is the app's channel URI.
//
// A Provider obtains an access token with the OAuth 2.0 client credentials
// grant and caches it until shortly before it expires. By default it uses
// the Microsoft Entra ID flow that the Windows App SDK requires: an app
// registration's client ID and secret, a token from
// login.microsoftonline.com/{tenant}/oauth2/v2.0/token and the scope
// https://wns.windows.com/.default. UWP apps registered in Partner Center
// use the legacy flow instead: set TokenURL to LegacyTokenURL, Scope to
// LegacyScope, ClientID to the package SID and ClientSecret to its secret.
// It implements [beam.Sender].
//
// A visible notification becomes a wns/toast with the title and body as its
// text lines and Data as the launch arguments; a silent one becomes a
// wns/raw notification whose payload is Data as a JSON object. Badge,
// Collapse, Thread and Priority are ignored.
//
// Responses map to statuses as follows: 404 and 410 are beam.Unregistered,
// as is a channel URI outside notify.windows.com; 401, 406, a 200 with
// X-WNS-Status channelthrottled, and 5xx are beam.Retryable, after one
// immediate retry with a new access token for 401; everything else is
// beam.Failed.
//
// Microsoft's documentation:
//   - https://learn.microsoft.com/windows/apps/develop/notifications/push-notifications/push-quickstart
//   - https://learn.microsoft.com/windows/apps/develop/notifications/push-notifications/wns-overview
//   - https://learn.microsoft.com/windows/apps/develop/notifications/push-notifications/push-request-response-headers
package wns

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/luminyra/beam"
	"github.com/luminyra/beam/internal/token"
	"github.com/luminyra/beam/internal/wire"
	"github.com/luminyra/veto"
)

// Scope is the Microsoft Entra ID scope for WNS.
const Scope = "https://wns.windows.com/.default"

// The legacy flow for UWP apps registered in Partner Center.
const (
	LegacyTokenURL = "https://login.live.com/accesstoken.srf"
	LegacyScope    = "notify.windows.com"
)

const (
	// maxPayload is the WNS payload limit; larger requests get 413.
	maxPayload = 5000
	// refreshEarly replaces an access token this long before it expires.
	refreshEarly = 5 * time.Minute
)

// Config configures a Provider. Its tags let github.com/luminyra/conf and
// YAML decoders fill it; Client and Now are set in code.
type Config struct {
	// TenantID is the Directory (tenant) ID of the Entra ID app
	// registration. It is required unless TokenURL is set.
	TenantID string `yaml:"tenant_id" json:"tenant_id" env:"TENANT_ID" usage:"Entra ID tenant ID"`
	// ClientID is the Application (client) ID, or the package SID for the
	// legacy flow.
	ClientID string `yaml:"client_id" json:"client_id" env:"CLIENT_ID" required:"true" usage:"Entra ID application ID, or package SID"`
	// ClientSecret is the client secret of the app registration.
	ClientSecret string `yaml:"client_secret" json:"client_secret" env:"CLIENT_SECRET" required:"true" secret:"true" usage:"client secret"`
	// TokenURL overrides the token endpoint. Empty derives it from TenantID.
	TokenURL string `yaml:"token_url" json:"token_url" env:"TOKEN_URL" usage:"token endpoint; empty uses the Entra ID tenant's"`
	// Scope overrides the requested scope. Empty means Scope.
	Scope string `yaml:"scope" json:"scope" env:"SCOPE" usage:"OAuth scope; empty uses https://wns.windows.com/.default"`

	// Client sends the requests. Nil selects a client with a 30-second
	// timeout.
	Client *http.Client `yaml:"-" json:"-"`
	// Now supplies the time. Nil uses time.Now.
	Now func() time.Time `yaml:"-" json:"-"`
}

// Validate reports every malformed setting. New applies the same checks.
func (cfg Config) Validate() error {
	return veto.All(
		veto.When(cfg.TokenURL == "", veto.Field("tenant_id", cfg.TenantID, veto.Required)),
		veto.Field("client_id", cfg.ClientID, veto.Required),
		veto.Field("client_secret", cfg.ClientSecret, veto.Required),
		veto.Field("token_url", cfg.TokenURL, func(s string) error {
			if u, err := url.Parse(s); s != "" && (err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http")) {
				return veto.Fail("INVALID_URL", "must be an absolute URL")
			}
			return nil
		}),
	)
}

// Provider sends notifications through WNS. It is safe for concurrent use.
type Provider struct {
	tokenURL string
	scope    string
	client   *http.Client
	now      func() time.Time
	tokens   token.Cache
	// allowHost reports whether a channel URI host belongs to WNS. Tests
	// replace it to reach a local server.
	allowHost func(host string) bool
}

// New validates cfg and returns a Provider. It does not request a token
// until the first Send.
func New(cfg Config) (*Provider, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("wns: invalid configuration: %w", err)
	}
	tokenURL := cfg.TokenURL
	if tokenURL == "" {
		tokenURL = "https://login.microsoftonline.com/" + url.PathEscape(cfg.TenantID) + "/oauth2/v2.0/token"
	}
	scope := cfg.Scope
	if scope == "" {
		scope = Scope
	}
	p := &Provider{tokenURL: tokenURL, scope: scope, client: cfg.Client, now: cfg.Now, allowHost: wnsHost}
	if p.client == nil {
		p.client = &http.Client{Timeout: 30 * time.Second}
	}
	if p.now == nil {
		p.now = time.Now
	}
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {cfg.ClientID},
		"client_secret": {cfg.ClientSecret},
		"scope":         {scope},
	}
	p.tokens = token.Cache{Early: refreshEarly, Now: p.now, Fetch: func(ctx context.Context) (token.Token, error) {
		return token.Post(ctx, p.client, tokenURL, form, p.now())
	}}
	return p, nil
}

// wnsHost accepts notify.windows.com and its subdomains. Microsoft asks
// senders never to post to a channel on another domain, which could leak
// the notification to whoever registered it.
func wnsHost(host string) bool {
	return host == "notify.windows.com" || strings.HasSuffix(host, ".notify.windows.com")
}

// Send posts n to the channel URI. See the package documentation for how
// the notification is translated and the responses classified.
func (p *Provider) Send(ctx context.Context, n beam.Notification, channel string) beam.Result {
	u, err := url.Parse(channel)
	if err != nil || u.Scheme != "https" || !p.allowHost(u.Hostname()) {
		return wire.Result(channel, beam.Unregistered, &beam.Error{Provider: "wns", Reason: "InvalidChannelURI",
			Message: "a channel URI must be an https URL on notify.windows.com"})
	}
	kind, contentType, body, err := payload(n)
	if err != nil {
		return wire.Result(channel, beam.Failed, &beam.Error{Provider: "wns", Reason: "InvalidPayload", Message: err.Error()})
	}
	if len(body) > maxPayload {
		return wire.Result(channel, beam.Failed, &beam.Error{Provider: "wns", StatusCode: http.StatusRequestEntityTooLarge, Reason: "PayloadTooLarge",
			Message: fmt.Sprintf("payload is %d bytes, more than the %d allowed", len(body), maxPayload)})
	}
	header := http.Header{}
	header.Set("Content-Type", contentType)
	header.Set("X-WNS-Type", kind)
	switch {
	case n.TTL < 0:
		header.Set("X-WNS-Cache-Policy", "no-cache")
	case n.TTL > 0:
		header.Set("X-WNS-Cache-Policy", "cache")
		header.Set("X-WNS-TTL", strconv.FormatInt(int64(n.TTL.Round(time.Second)/time.Second), 10))
	}
	res, unauthorized := p.post(ctx, channel, header, body)
	if unauthorized != "" {
		// Microsoft: request a new access token and resend once.
		p.tokens.Invalidate(unauthorized)
		res, _ = p.post(ctx, channel, header, body)
	}
	return res
}

func (p *Provider) post(ctx context.Context, channel string, header http.Header, body []byte) (res beam.Result, unauthorized string) {
	bearer, err := p.tokens.Get(ctx)
	if err != nil {
		return wire.Transport(channel, err), ""
	}
	// Send checked that the channel parses, so building the request cannot
	// fail.
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, channel, bytes.NewReader(body))
	req.Header = header.Clone()
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := p.client.Do(req)
	if err != nil {
		return wire.Transport(channel, err), ""
	}
	wire.ReadBody(resp)
	res = beam.Result{Token: channel, ID: resp.Header.Get("X-WNS-Msg-ID")}
	status := resp.Header.Get("X-WNS-Status")
	if resp.StatusCode == http.StatusOK && status != "channelthrottled" {
		// "dropped" is also a 200: WNS discards a toast for an offline
		// device that it does not cache.
		res.Status = beam.Sent
		return res, ""
	}
	e := &beam.Error{Provider: "wns", StatusCode: resp.StatusCode, Reason: reason(resp.StatusCode, status),
		Message: resp.Header.Get("X-WNS-Error-Description")}
	res.Err = e
	switch code := resp.StatusCode; {
	case code == http.StatusNotFound, code == http.StatusGone:
		// The channel URI is unknown or expired; channels last 30 days. WNS
		// also answers 410 when it has blocked the sending domain for
		// abuse, without a distinct code.
		res.Status = beam.Unregistered
	case code == http.StatusUnauthorized, code == http.StatusNotAcceptable,
		code == http.StatusOK, code >= 500:
		// An expired access token, throttling (406 or channelthrottled),
		// or a server error.
		res.Status = beam.Retryable
		res.RetryAfter = wire.RetryAfter(resp.Header, p.now())
	default:
		// 400, 403 (credentials of another app), 405, 413.
		res.Status = beam.Failed
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return res, bearer
	}
	return res, ""
}

// reason names a WNS failure, which the service reports only as an HTTP
// status and headers.
func reason(code int, status string) string {
	switch {
	case status == "channelthrottled":
		return "ChannelThrottled"
	case code == http.StatusNotFound:
		return "ChannelNotFound"
	case code == http.StatusGone:
		return "ChannelExpired"
	case code == http.StatusNotAcceptable:
		return "Throttled"
	case code == http.StatusUnauthorized:
		return "InvalidToken"
	}
	return http.StatusText(code)
}

// payload builds a raw notification for a silent n, carrying the data as a
// JSON object, and a toast otherwise.
func payload(n beam.Notification) (kind, contentType string, body []byte, err error) {
	if n.Silent {
		data := n.Data
		if data == nil {
			data = map[string]string{}
		}
		body, err = json.Marshal(data, json.Deterministic(true))
		return "wns/raw", "application/octet-stream", body, err
	}
	return "wns/toast", "text/xml", toastXML(n), nil
}

// toastXML builds a ToastGeneric toast with the title and body as its two
// text lines. The data becomes the launch argument, a query string the app
// receives when the user clicks the toast.
func toastXML(n beam.Notification) []byte {
	var buf bytes.Buffer
	escape := func(s string) { _ = xml.EscapeText(&buf, []byte(s)) } // a bytes.Buffer does not fail
	buf.WriteString(`<toast`)
	if len(n.Data) > 0 {
		q := url.Values{}
		for k, v := range n.Data {
			q.Set(k, v)
		}
		buf.WriteString(` launch="`)
		escape(q.Encode())
		buf.WriteString(`"`)
	}
	buf.WriteString(`><visual><binding template="ToastGeneric">`)
	for _, text := range []string{n.Title, n.Body} {
		if text != "" {
			buf.WriteString(`<text>`)
			escape(text)
			buf.WriteString(`</text>`)
		}
	}
	buf.WriteString(`</binding></visual>`)
	if n.Sound != "" && n.Sound != "default" {
		// A sound such as ms-winsoundevent:Notification.IM.
		buf.WriteString(`<audio src="`)
		escape(n.Sound)
		buf.WriteString(`"/>`)
	}
	buf.WriteString(`</toast>`)
	return buf.Bytes()
}
