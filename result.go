package beam

import (
	"fmt"
	"strconv"
	"time"
)

// Status classifies the outcome of sending to one device token.
type Status uint8

const (
	// Failed is a permanent failure for this notification, such as a payload
	// that is too large or a misconfigured credential. Sending it again
	// unchanged fails the same way, but the token may still be valid. It is
	// the zero value, so a Result that was never filled in is not a success.
	Failed Status = iota
	// Sent means the push service accepted the notification. It does not
	// confirm delivery to the device.
	Sent
	// Unregistered means the token is no longer valid: the app was
	// uninstalled, the user turned notifications off, or the token expired.
	// Delete the token and stop sending to it until the device registers
	// again.
	Unregistered
	// Retryable is a temporary failure, such as throttling, a service outage
	// or a network error. Result.RetryAfter, when positive, is the wait the
	// service asked for.
	Retryable
)

var statusNames = [...]string{"failed", "sent", "unregistered", "retryable"}

// String returns the lowercase name of s, such as "unregistered".
func (s Status) String() string {
	if int(s) < len(statusNames) {
		return statusNames[s]
	}
	return "status(" + strconv.Itoa(int(s)) + ")"
}

// Target addresses one device: the name of the provider that the Router
// sends through, such as "apns" or "fcm", and the device token, FCM
// registration token or WNS channel URI.
type Target struct {
	Provider string
	Token    string
}

// Result is the outcome of sending a notification to one Target.
type Result struct {
	Target
	// Status classifies the outcome.
	Status Status
	// ID is the identifier the service assigned to an accepted notification,
	// when it returns one: the apns-id, the FCM message name or the WNS
	// message ID.
	ID string
	// RetryAfter is the delay a Retryable failure asked for, from a
	// Retry-After header or the service's documented minimum. Zero means
	// none was given.
	RetryAfter time.Duration
	// Err describes a failure. It is nil exactly when Status is Sent, and an
	// *Error when the push service rejected the request.
	Err error
}

// OK reports whether the push service accepted the notification.
func (r Result) OK() bool { return r.Status == Sent }

// Results holds one Result per Target, in the order of the targets.
type Results []Result

// Unregistered returns the targets whose tokens are no longer valid. Delete
// them from storage.
func (rs Results) Unregistered() []Target { return rs.targets(Unregistered) }

// Retryable returns the targets that failed temporarily and are worth
// sending to again later.
func (rs Results) Retryable() []Target { return rs.targets(Retryable) }

func (rs Results) targets(s Status) []Target {
	var out []Target
	for _, r := range rs {
		if r.Status == s {
			out = append(out, r.Target)
		}
	}
	return out
}

// Error is a rejection reported by a push service.
type Error struct {
	// Provider names the service: "apns", "fcm" or "wns".
	Provider string
	// StatusCode is the HTTP status of the response.
	StatusCode int
	// Reason is the service's error code, such as "BadDeviceToken" from
	// APNs, "UNREGISTERED" from FCM or "ChannelExpired" for a WNS 410. It
	// can be empty.
	Reason string
	// Message is the service's description of the error, if any.
	Message string
}

// Error returns the rejection as one line, such as "beam: apns: HTTP 400 BadDeviceToken".
func (e *Error) Error() string {
	msg := fmt.Sprintf("beam: %s: HTTP %d", e.Provider, e.StatusCode)
	if e.Reason != "" {
		msg += " " + e.Reason
	}
	if e.Message != "" {
		msg += ": " + e.Message
	}
	return msg
}
