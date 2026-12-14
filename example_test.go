package beam_test

import (
	"context"
	"fmt"
	"time"

	"github.com/luminyra/beam"
	"github.com/luminyra/resil"
)

// fakeAPNs stands in for an apns.Provider: it reports one token as
// uninstalled.
var fakeAPNs = beam.SenderFunc(func(_ context.Context, _ beam.Notification, token string) beam.Result {
	if token == "stale" {
		return beam.Result{Status: beam.Unregistered, Err: &beam.Error{Provider: "apns", StatusCode: 410, Reason: "Unregistered"}}
	}
	return beam.Result{Status: beam.Sent, ID: "id-" + token}
})

// fakeFCM stands in for an fcm.Provider.
var fakeFCM = beam.SenderFunc(func(_ context.Context, _ beam.Notification, token string) beam.Result {
	return beam.Result{Status: beam.Sent, ID: "projects/chat/messages/" + token}
})

// A chat service notifies every device of an offline recipient and deletes
// the tokens that are no longer valid.
func Example() {
	router := beam.Router{Senders: map[string]beam.Sender{
		"apns": fakeAPNs, // apns.New(apns.Config{...})
		"fcm":  fakeFCM,  // fcm.New(fcm.Config{...})
	}}
	n := beam.Notification{
		Title:    "Ada",
		Body:     "Are we still on for lunch?",
		Badge:    new(3),
		Sound:    "default",
		Thread:   "conversation-42",
		Collapse: "conversation-42",
		Data:     map[string]string{"conversation": "42"},
	}
	results := router.Send(context.Background(), n,
		beam.Target{Provider: "apns", Token: "iphone"},
		beam.Target{Provider: "apns", Token: "stale"},
		beam.Target{Provider: "fcm", Token: "pixel"},
	)
	for _, r := range results {
		fmt.Println(r.Provider, r.Token, r.Status)
	}
	for _, t := range results.Unregistered() {
		fmt.Println("delete", t.Token)
	}
	// Output:
	// apns iphone sent
	// apns stale unregistered
	// fcm pixel sent
	// delete stale
}

// Retry temporary failures, honoring a short Retry-After from the service.
func ExampleRouter_retry() {
	attempts := 0
	busy := beam.SenderFunc(func(context.Context, beam.Notification, string) beam.Result {
		attempts++
		if attempts == 1 {
			return beam.Result{Status: beam.Retryable, RetryAfter: 10 * time.Millisecond}
		}
		return beam.Result{Status: beam.Sent}
	})
	router := beam.Router{
		Senders:       map[string]beam.Sender{"fcm": busy},
		Retry:         &resil.Retry{Attempts: 3, Delay: 5 * time.Millisecond},
		MaxRetryAfter: time.Second,
	}
	r := router.Send(context.Background(), beam.Notification{Silent: true}, beam.Target{Provider: "fcm", Token: "pixel"})[0]
	fmt.Println(r.Status, "after", attempts, "attempts")
	// Output: sent after 2 attempts
}

// A provider for another push service implements Sender.
func ExampleSender() {
	var vendor beam.Sender = beam.SenderFunc(func(ctx context.Context, n beam.Notification, token string) beam.Result {
		// POST n to the vendor's API and classify the response.
		return beam.Result{Status: beam.Sent}
	})
	router := beam.Router{Senders: map[string]beam.Sender{"huawei": vendor}}
	r := router.Send(context.Background(), beam.Notification{Title: "Hi"}, beam.Target{Provider: "huawei", Token: "t"})
	fmt.Println(r[0].OK())
	// Output: true
}
