# Changelog

## [Unreleased]

## [0.4.2] - 2026-12-29

Released as `v0.4.2`.

### Dependencies

- [`beam`](https://github.com/luminyra/beam/compare/v0.4.1...v0.4.2) updates its Go module dependencies, including `conc v0.6.0`, `resil v0.8.1`, `veto v0.4.1`.

## [0.4.1] - 2026-12-27

Released as `v0.4.1`.

### Fixed

- fcm: the error about credentials of another type than `service_account` no longer quotes the type.

## [0.4.0] - 2026-12-23

Released as `v0.4.0`.

### Added

- `platforms.Config` holds the optional configurations of APNs, its sandbox, FCM and WNS. `Router` opens a `beam.Router` with a sender for each one in use, named `apns`, `apns_sandbox`, `fcm` and `wns`; `Validate` reports malformed settings by field, and `Configured` whether any service is in use. The package imports every provider; `beam` and the provider packages do not import it.

### Changed

- `Router` waits for a result's `RetryAfter` through `resil.Retry.WaitFor` instead of a timer of its own. The waits are as long as before, and `Retry.OnRetry` now gets the whole wait instead of only the backoff. `Retry.WaitFor` is ignored, like `Retry.Retryable`.
- Requires resil v0.8.0.

## [0.3.0] - 2026-12-18

Released as `v0.3.0`.

### Changed

- APNs, FCM and WNS read `Retry-After` with `resil.ParseRetryAfter` from resil v0.7.0, still capped at 24 hours. Delay-seconds must be plain digits, so a value such as `+5` is now ignored. An explicit `Retry-After: 0` or a past date counts as given: after FCM `QUOTA_EXCEEDED` it no longer falls back to the one-minute minimum.

## [0.2.1] - 2026-12-18

Released as `v0.2.1`.

### Fixed

- FCM and WNS keep sending with the cached access token when refreshing it shortly before expiry fails, trying the refresh again every 10 seconds, instead of failing every send until the refresh succeeds. The error is returned only once the token has expired.

## [0.2.0] - 2026-12-16

Released as `v0.2.0`.

### Changed

- `apns.Config`, `fcm.Config` and `wns.Config` carry `toml` tags instead of `yaml` tags, so services load them from TOML files with `github.com/luminyra/codec/toml` and `conf`.

## [0.1.1] - 2026-12-15

Released as `v0.1.1`.

- Bound shared token requests, round positive FCM and WNS TTLs up and support APNs certificate clients with an implicit transport.

## [0.1.0] - 2026-12-14

Released as `v0.1.0`.

### Added

- `Notification` describes a push once for every platform: title, body, badge, sound, category, thread, collapse key, Android channel, priority, TTL (with `NoStore`), custom data, silent delivery and mutable content.
- `Sender` sends to one device token and returns a `Result` whose `Status` is `Sent`, `Unregistered` (delete the token), `Retryable` (with `RetryAfter`) or `Failed`. Push service rejections are `*Error` values with the HTTP status and the service's reason.
- `Router` sends to many `Target` values through the `Sender` named by each target's provider, with bounded concurrency through `conc` and optional retries through `resil` that honor Retry-After. `Results.Unregistered` lists the tokens to delete.
- `apns` sends to iOS, iPadOS and macOS over HTTP/2 with an ES256 provider token signed by a .p8 key, replaced every 50 minutes, or with a TLS client certificate. It sets apns-topic, apns-push-type, apns-priority, apns-expiration and apns-collapse-id, and supports VoIP pushes to PushKit tokens.
- `fcm` sends through the FCM HTTP v1 API with a service account: an RS256 JWT assertion is exchanged for an OAuth 2.0 access token, cached until five minutes before it expires and fetched once for concurrent callers.
- `wns` sends toast and raw notifications to Windows channel URIs, with an access token from Microsoft Entra ID or, for UWP apps, the legacy login.live.com flow.
