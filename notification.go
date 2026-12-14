package beam

import "time"

// Notification is the provider-neutral content of a push. Each provider
// translates the fields it supports and ignores the rest, as its package
// documentation describes. The zero value is a valid, empty alert.
type Notification struct {
	// Title and Body are the visible text. Both are ignored when Silent is
	// set.
	Title string
	Body  string

	// Badge sets the app icon badge: APNs aps.badge, Android
	// notification_count. Nil leaves the badge unchanged and new(0) clears
	// it on Apple platforms.
	Badge *int

	// Sound names a sound file bundled with the app, or "default" for the
	// system sound. Empty plays no sound on Apple platforms and the channel
	// sound on Android.
	Sound string

	// Category selects the actions offered with the notification: the APNs
	// category and the Android click_action.
	Category string

	// Thread groups related notifications, such as the messages of one
	// conversation: the APNs thread-id.
	Thread string

	// Collapse replaces an earlier notification with the same key, so that a
	// device that was offline sees only the latest: apns-collapse-id (at most
	// 64 bytes) and the Android collapse_key and tag. FCM keeps at most four
	// collapse keys per device at a time.
	Collapse string

	// Channel is the Android notification channel. Empty uses the channel
	// configured in the FCM provider, or the app's default.
	Channel string

	// Priority asks for immediate delivery or lets the device save power.
	// The zero value selects High for visible notifications and Normal for
	// silent ones.
	Priority Priority

	// TTL is how long the push service keeps the notification for an offline
	// device. Zero uses the provider's default, which is up to 30 days on
	// APNs and 4 weeks on FCM. NoStore delivers only to a device that is
	// online now.
	TTL time.Duration

	// Data is delivered to the app: as custom top-level keys on APNs, as the
	// data map on FCM, and as the raw payload or toast launch arguments on
	// WNS. Avoid the keys "aps", "from" and "message_type" and prefixes
	// "google." and "gcm.", which the services reserve.
	Data map[string]string

	// Silent sends a background notification that wakes the app without
	// showing anything: content-available on APNs, a data-only message on
	// FCM and a raw notification on WNS. Platforms throttle silent pushes,
	// so do not rely on them for time-critical delivery.
	Silent bool

	// MutableContent lets an Apple notification service extension modify the
	// content before it is shown, for example to decrypt an end-to-end
	// encrypted message.
	MutableContent bool
}

// NoStore, as Notification.TTL, asks the push service not to store the
// notification: a device that is offline never receives it. APNs and FCM
// then attempt delivery once; WNS sends it with caching disabled.
const NoStore time.Duration = -1

// Priority is the delivery priority of a notification.
type Priority uint8

const (
	// Auto is High for visible notifications and Normal for silent ones.
	Auto Priority = iota
	// High delivers immediately and may wake the device: apns-priority 10,
	// Android HIGH.
	High
	// Normal lets the device batch delivery to save power: apns-priority 5,
	// Android NORMAL.
	Normal
)

// DeliveryPriority returns High or Normal, applying the Auto rule.
func (n Notification) DeliveryPriority() Priority {
	if n.Priority == Auto {
		if n.Silent {
			return Normal
		}
		return High
	}
	return n.Priority
}
