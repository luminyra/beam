<img align="right" src="https://images.luminyra.dev/luminyra/github/beam/logo-v5.webp" alt="An amber notification burst above a dark handset." width="96" height="96">

# beam

[![Go Reference](https://pkg.go.dev/badge/github.com/luminyra/beam.svg)](https://pkg.go.dev/github.com/luminyra/beam)
[![CI](https://github.com/luminyra/beam/actions/workflows/ci.yml/badge.svg)](https://github.com/luminyra/beam/actions/workflows/ci.yml)
[![Go Report Card](https://goreportcard.com/badge/github.com/luminyra/beam)](https://goreportcard.com/report/github.com/luminyra/beam)
[![Go 1.27+](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/doc/devel/release)

beam sends push notifications to devices that are not connected to your service, through Apple Push Notification service, Firebase Cloud Messaging and Windows Push Notification Services. Describe a notification once and send it to every device of a user. Each send returns a result that says whether the token must be deleted, retried later or left alone.

- **One notification, every platform.** Title, body, badge, sound, conversation thread, collapse key, priority, TTL, custom data, silent wake-ups and mutable content for end-to-end encrypted previews.
- **Built on the standard library.** HTTP/2 to APNs with an ES256 provider token or a client certificate, FCM HTTP v1 with a service account, and WNS with Microsoft Entra ID. No vendor SDKs.
- **Token hygiene.** Every outcome is `Sent`, `Unregistered`, `Retryable` or `Failed`, so your service can prune dead tokens and reschedule throttled sends.
- **Fan-out.** A `Router` sends to many devices with bounded concurrency, picks the provider of each token and retries temporary failures, honoring `Retry-After`.

<p align="center">
  <img src="https://images.luminyra.dev/luminyra/github/beam/cover-v4.webp" alt="A megaphone broadcasts a notification in widening waves." width="640">
</p>

## Contents

- [When to use it](#when-to-use-it) · [Install](#install) · [Getting started](#getting-started)
- [Common tasks](#common-tasks) · [How it works](#how-it-works) · [API at a glance](#api-at-a-glance) · [Development](#development)

## When to use it

Use beam when a user is offline from your app's own connection, for example a chat message for a recipient whose WebSocket is closed, an incoming call for a phone that is asleep, or a mention on a desktop app that is not running. beam talks to the push services directly. It does not store device tokens, queue notifications or decide who is offline; keep the tokens in your database and send through a durable queue if a notification must survive a restart.

The Android vendor channels used on phones sold in China (Huawei, Honor, Xiaomi, OPPO, vivo) are not built in. Each can be added as its own `Sender`; see [Add another push service](#add-another-push-service).

## Install

```sh
go get github.com/luminyra/beam
```

Requires Go 1.27 or later. The module imports the standard library and four Luminyra modules: `conc`, `errs`, `resil` and `veto`. The providers live in the same module as `beam/apns`, `beam/fcm` and `beam/wns`; import only those you use.

## Getting started

This service notifies every device of an offline recipient and deletes the tokens that are no longer valid.

```go
package main

import (
	"context"
	"log"
	"os"

	"github.com/luminyra/beam"
	"github.com/luminyra/beam/apns"
	"github.com/luminyra/beam/fcm"
)

func main() {
	key, err := os.ReadFile("AuthKey_ABC123DEFG.p8")
	if err != nil {
		log.Fatal(err)
	}
	ios, err := apns.New(apns.Config{Topic: "com.example.chat", TeamID: "DEF123GHIJ", KeyID: "ABC123DEFG", Key: string(key)})
	if err != nil {
		log.Fatal(err)
	}
	credentials, err := os.ReadFile("service-account.json")
	if err != nil {
		log.Fatal(err)
	}
	android, err := fcm.New(fcm.Config{Credentials: string(credentials)})
	if err != nil {
		log.Fatal(err)
	}

	router := beam.Router{Senders: map[string]beam.Sender{"apns": ios, "fcm": android}}
	results := router.Send(context.Background(), beam.Notification{
		Title:    "Ada",
		Body:     "Are we still on for lunch?",
		Badge:    new(3),
		Sound:    "default",
		Thread:   "conversation-42",
		Collapse: "conversation-42",
		Data:     map[string]string{"conversation": "42"},
	},
		beam.Target{Provider: "apns", Token: "00fc13adff785122b4ad28809a3420982341241421348097878e577c991de8f0"},
		beam.Target{Provider: "fcm", Token: "registration-token"},
	)
	for _, t := range results.Unregistered() {
		log.Printf("delete %s token %s", t.Provider, t.Token)
	}
}
```

Store each device token with the name of the provider that issued it. The names are yours: use `"apns"`, `"apns_voip"`, `"fcm"` and `"wns"`, or anything else, as long as the router has a sender for each. These match the provider names ward stores with push tokens.

## Common tasks

### Act on results

<p align="center"><a href="https://images.luminyra.dev/luminyra/github/beam/demo-v4.webp"><img src="https://images.luminyra.dev/luminyra/github/beam/demo-v4.webp" alt="APNs acceptance leaves the token in place. Remove an unregistered token and retry a throttled request later." width="760"></a></p>

| Status | Meaning | What to do |
| --- | --- | --- |
| `beam.Sent` | The push service accepted the notification. Delivery to the device is not confirmed. | Nothing. Log `Result.ID` for support requests. |
| `beam.Unregistered` | The token is no longer valid: the app was uninstalled, notifications were turned off, or the token or channel expired. | Delete the token. The app sends a new one when it registers again. |
| `beam.Retryable` | Throttling, a service outage, an expired access token or a network error. | Send again later, after `Result.RetryAfter` when it is set. |
| `beam.Failed` | The service rejected this notification or the credentials, such as a payload that is too large or a key for another team. | Fix the notification or the configuration. Keep the token. |

`Result.Err` is nil for `Sent`. For a rejection it is a `*beam.Error` with the provider, the HTTP status and the service's reason, such as `BadDeviceToken` or `UNREGISTERED`.

### Retry temporary failures

```go
router := beam.Router{
	Senders:       senders,
	Concurrency:   32,
	Retry:         &resil.Retry{Attempts: 3, Delay: 500 * time.Millisecond, Jitter: 0.2},
	MaxRetryAfter: 30 * time.Second,
}
```

Only `Retryable` results are retried. When the service sends `Retry-After`, the next attempt waits at least that long, and `Retry.OnRetry` gets that wait. `Retry.Retryable` and `Retry.WaitFor` are ignored. A `Retry-After` longer than `MaxRetryAfter` (one minute by default) ends the retries and returns the result, so that a queue can reschedule the send instead of holding a goroutine.

### Ring a phone for a call

VoIP pushes go to the separate PushKit token, with their own topic and push type. Register a second APNs provider under its own name.

```go
calls, err := apns.New(apns.Config{
	Topic:    "com.example.chat.voip",
	PushType: apns.VoIP,
	TeamID:   "DEF123GHIJ",
	KeyID:    "ABC123DEFG",
	Key:      string(key),
})
router.Senders["apns_voip"] = calls
router.Send(ctx, beam.Notification{Data: map[string]string{"call": "7", "caller": "Ada"}},
	beam.Target{Provider: "apns_voip", Token: pushKitToken})
```

On Android, send a high-priority data message with `Silent: true, Priority: beam.High` and show the call screen from the app.

### Wake the app silently

`Silent: true` sends a background notification: `content-available` on APNs, a data-only message on FCM and a raw notification on WNS. The app receives `Data` and shows nothing by itself. Use it to sync a conversation. For an end-to-end encrypted message, send a visible notification with `MutableContent: true` instead, so that a notification service extension can decrypt it before it is shown. The platforms throttle silent pushes, so do not rely on them for time-critical delivery.

### Configure the providers

Each provider's `Config` carries `toml`, `json` and `env` tags for `github.com/luminyra/conf`, marks secrets with `secret:"true"` and has a `Validate` method. Nest them in your service configuration:

```go
type Config struct {
	APNs apns.Config `toml:"apns" env:"APNS"` // APNS_TOPIC, APNS_TEAM_ID, APNS_KEY_ID, APNS_KEY
	FCM  fcm.Config  `toml:"fcm" env:"FCM"`   // FCM_CREDENTIALS, FCM_CHANNEL
	WNS  wns.Config  `toml:"wns" env:"WNS"`   // WNS_TENANT_ID, WNS_CLIENT_ID, WNS_CLIENT_SECRET
}
```

| Provider | Credentials | Notes |
| --- | --- | --- |
| `apns` | `TeamID`, `KeyID` and the PEM content of the .p8 `Key`, or a `Certificate` | Set `Development` for apps signed with a development profile. A token from the other environment is reported as `Unregistered`. |
| `fcm` | `Credentials`, the service account key JSON | `ProjectID` defaults to the credentials' project. `Channel` sets the default Android notification channel. |
| `wns` | `TenantID`, `ClientID` and `ClientSecret` of a Microsoft Entra ID app registration | For a UWP app registered in Partner Center, set `TokenURL: wns.LegacyTokenURL`, `Scope: wns.LegacyScope` and the package SID as `ClientID`. |

### Open a router from configuration

`beam/platforms` does this for a service that takes all the push services of an app from its configuration. Each one is optional, and one left out gets no sender:

```go
type App struct {
	ID   string           `toml:"id"`
	Push platforms.Config `toml:"push"` // tables push.apns, push.apns_sandbox, push.fcm, push.wns
}

if app.Push.Configured() {
	router, err := app.Push.Router()
	if err != nil {
		return err
	}
	router.Retry = &resil.Retry{Attempts: 3, Delay: 500 * time.Millisecond}
}
```

The senders are named `platforms.APNs` (`"apns"`), `platforms.APNsSandbox` (`"apns_sandbox"`), `platforms.FCM` (`"fcm"`) and `platforms.WNS` (`"wns"`). `apns_sandbox` always uses Apple's sandbox server, so one service can reach both production and development builds. `Validate` reports malformed settings by field, such as `apns.topic`. The fields are pointers, which `conf` does not fill from the environment; use the providers' own `Config` for that.

The package imports every provider. To send through one service only, import its package and make the `Router` yourself, as in [Getting started](#getting-started).

### Add another push service

A provider is any `beam.Sender`: a method that sends one notification to one token and classifies the response.

```go
type Sender interface {
	Send(ctx context.Context, n beam.Notification, token string) beam.Result
}
```

A vendor channel such as Huawei Push Kit, Honor, Xiaomi, OPPO or vivo implements it with the vendor's HTTP API and maps the vendor's "token invalid" codes to `Unregistered`. Register it under a new name, such as `"huawei"`, and store the vendor's tokens under that name. `beam.SenderFunc` adapts a function, which also suits tests.

## How it works

`Router.Send` runs one send per target with at most `Concurrency` in flight (64 by default) through `conc.Parallel`, and returns the results in target order. A target whose provider has no sender fails with `ErrUnknownProvider`. If the context ends first, the targets not yet sent are `Retryable` with the context's cause. Retries use `resil.Retry` for backoff, per target.

Shared token refreshes have a 30-second deadline. FCM and WNS round positive TTLs up to whole seconds. APNs certificate clients without an explicit transport clone the default HTTP transport.

**APNs.** The provider posts JSON to `/3/device/<token>` over HTTP/2 and keeps its connections open between sends, as Apple asks. The provider token is an ES256 JWT with `kid` (the key ID), `iss` (the team ID) and `iat`. It is signed once and reused for `TokenRefresh`, 50 minutes by default: Apple rejects a token older than an hour and refuses new tokens more often than every 20 minutes. After `ExpiredProviderToken` the token is replaced on the next send, unless it is younger than 20 minutes. Visible notifications use push type `alert` and priority 10, silent ones `background` and priority 5, which Apple requires. `TTL` becomes `apns-expiration` (`0` for `NoStore`), and `Collapse` becomes `apns-collapse-id`. Payloads are checked against the 4 KB limit, 5 KB for VoIP, before they are sent. 410 `Unregistered` or `ExpiredToken`, and 400 `BadDeviceToken`, are `Unregistered`; 429, 500, 503 and `ExpiredProviderToken` are `Retryable`; everything else is `Failed`.

**FCM.** The provider signs an RS256 assertion with the service account key (`iss` the account's email, `scope` firebase.messaging, `aud` the token URL, valid for an hour) and exchanges it at `oauth2.googleapis.com/token` with the `jwt-bearer` grant. The access token is cached until five minutes before it expires, and concurrent sends share one fetch. A 401 drops the token and the send is tried once more with a new one. Messages carry a `notification` block, a `data` map and an `android` block with priority, `ttl` (at most four weeks, `0s` for `NoStore`), `collapse_key`, channel, tag, click action and notification count. Silent notifications are data-only. An `apns` block carries badge, sound, thread and silent delivery for iOS apps registered with Firebase. `UNREGISTERED`, and `INVALID_ARGUMENT` that names the token field, are `Unregistered`; 429, 500, 503 and an expired access token are `Retryable`, with a one-minute minimum after `QUOTA_EXCEEDED` as Google asks. `SENDER_ID_MISMATCH` and a 404 without `UNREGISTERED`, such as for an unknown project, are `Failed`, so a misconfiguration cannot prune every token.

**WNS.** The provider requests an access token with the client credentials grant, by default from `login.microsoftonline.com/{tenant}/oauth2/v2.0/token` with the scope `https://wns.windows.com/.default`, the flow Microsoft documents for Windows App SDK apps, and caches it like FCM. Visible notifications are `wns/toast` with a ToastGeneric binding whose two text lines are the title and body; `Data` becomes the toast's launch arguments as a query string. Silent notifications are `wns/raw` with `Data` as a JSON object. `TTL` sets `X-WNS-TTL` and caching; `NoStore` disables caching. Channel URIs must be HTTPS on `notify.windows.com`, as Microsoft requires; any other URI is `Unregistered` without a request. 404 and 410 are `Unregistered`; 401, 406, `channelthrottled`, 500 and 503 are `Retryable`; other errors are `Failed`. Badge, collapse and thread have no toast equivalent and are ignored.

## API at a glance

| Task | API |
| --- | --- |
| Describe a notification | `Notification`, `Priority` (`Auto`, `High`, `Normal`), `NoStore` |
| Send to many devices | `Router.Send`, `Target`, `Router.Senders`, `Router.Retry` |
| Inspect outcomes | `Result`, `Status` (`Sent`, `Unregistered`, `Retryable`, `Failed`), `Results.Unregistered`, `Results.Retryable`, `Error` |
| Send through APNs | `apns.New`, `apns.Config`, `apns.PushType` (`Alert`, `Background`, `VoIP`) |
| Send through FCM | `fcm.New`, `fcm.Config` |
| Send through WNS | `wns.New`, `wns.Config`, `wns.LegacyTokenURL`, `wns.LegacyScope` |
| Open a router from configuration | `platforms.Config`, `Config.Router`, `Config.Validate`, `Config.Configured` |
| Add a push service | `Sender`, `SenderFunc` |

## Development

`make check` checks formatting and module metadata, vets the module, runs shuffled race tests with at least 95% statement coverage across all packages, and runs the examples. The provider tests run against `httptest` servers, HTTP/2 with TLS for APNs. They verify the request headers and payloads, the signatures and claims of the provider token and the service account assertion, token caching, refresh and single-flight fetching, and the classification of every documented error response. The module and its tests depend only on the Go standard library and Luminyra packages.

The behavior follows the services' documentation:

- APNs: [Sending notification requests](https://developer.apple.com/documentation/usernotifications/sending-notification-requests-to-apns), [Establishing a token-based connection](https://developer.apple.com/documentation/usernotifications/establishing-a-token-based-connection-to-apns), [Handling notification responses](https://developer.apple.com/documentation/usernotifications/handling-notification-responses-from-apns)
- FCM: [Send with the HTTP v1 API](https://firebase.google.com/docs/cloud-messaging/send/v1-api), [projects.messages](https://firebase.google.com/docs/reference/fcm/rest/v1/projects.messages), [ErrorCode](https://firebase.google.com/docs/reference/fcm/rest/v1/ErrorCode), [OAuth 2.0 for service accounts](https://developers.google.com/identity/protocols/oauth2/service-account)
- WNS: [Push notifications quickstart](https://learn.microsoft.com/windows/apps/develop/notifications/push-notifications/push-quickstart), [WNS overview](https://learn.microsoft.com/windows/apps/develop/notifications/push-notifications/wns-overview), [Request and response headers](https://learn.microsoft.com/windows/apps/develop/notifications/push-notifications/push-request-response-headers)

## Versioning

beam follows [semantic versioning](https://semver.org/). Minor releases before v1.0 may change the API. Changes are listed in the [changelog](CHANGELOG.md).

## Contributing

Questions, bug reports and pull requests are welcome. See the [contributing guide](https://github.com/luminyra/.github/blob/main/CONTRIBUTING.md) and [security policy](https://github.com/luminyra/.github/blob/main/SECURITY.md).

beam is released under the [MIT License](LICENSE).
