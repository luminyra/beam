// Package beam sends push notifications to devices that are offline from
// the app's own connection, through the platform push services.
//
// A [Notification] describes the content once for every platform. A
// [Sender] delivers it to one device token; the sub-packages provide one for
// each service:
//
//   - github.com/luminyra/beam/apns: Apple Push Notification service, for
//     iOS, iPadOS and macOS.
//   - github.com/luminyra/beam/fcm: Firebase Cloud Messaging HTTP v1, for
//     Android and other Firebase clients.
//   - github.com/luminyra/beam/wns: Windows Push Notification Services.
//
// A [Router] sends to many [Target] values at once, choosing each target's
// Sender by provider name, with bounded concurrency and optional retries.
// Package github.com/luminyra/beam/platforms opens one from the
// configuration of all three services.
//
// # Results
//
// Every send yields a [Result]. Its [Status] tells the caller what to do:
// nothing for Sent, delete the token for Unregistered, send again later for
// Retryable (after Result.RetryAfter, when set), and fix the notification or
// configuration for Failed. Each provider documents how it maps its
// service's responses to these statuses.
//
// # Adding a provider
//
// A push service that is not built in, such as the vendor channels of
// Android phones sold in China (Huawei, Honor, Xiaomi, OPPO, vivo), plugs in
// as another Sender under its own provider name.
package beam
