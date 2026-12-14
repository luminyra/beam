package apns_test

import (
	"context"
	"log"
	"os"

	"github.com/luminyra/beam"
	"github.com/luminyra/beam/apns"
)

// Send an alert with a provider token signed by an APNs .p8 key.
func Example() {
	key, err := os.ReadFile("AuthKey_ABC123DEFG.p8")
	if err != nil {
		log.Fatal(err)
	}
	provider, err := apns.New(apns.Config{
		Topic:  "com.example.chat",
		TeamID: "DEF123GHIJ",
		KeyID:  "ABC123DEFG",
		Key:    string(key),
	})
	if err != nil {
		log.Fatal(err)
	}
	res := provider.Send(context.Background(), beam.Notification{Title: "Ada", Body: "Lunch?"}, "00fc13adff78…")
	if res.Status == beam.Unregistered {
		log.Print("delete the token")
	}
}

// Ring a PushKit token for an incoming call with a second provider.
func Example_voip() {
	key, _ := os.ReadFile("AuthKey_ABC123DEFG.p8")
	calls, err := apns.New(apns.Config{
		Topic:    "com.example.chat.voip",
		PushType: apns.VoIP,
		TeamID:   "DEF123GHIJ",
		KeyID:    "ABC123DEFG",
		Key:      string(key),
	})
	if err != nil {
		log.Fatal(err)
	}
	router := beam.Router{Senders: map[string]beam.Sender{"apns_voip": calls}}
	router.Send(context.Background(), beam.Notification{Data: map[string]string{"call": "7"}},
		beam.Target{Provider: "apns_voip", Token: "pushkit-token"})
}
