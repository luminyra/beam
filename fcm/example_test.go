package fcm_test

import (
	"context"
	"log"
	"os"

	"github.com/luminyra/beam"
	"github.com/luminyra/beam/fcm"
)

// Send a message with a service account key downloaded from the Firebase
// console.
func Example() {
	credentials, err := os.ReadFile("service-account.json")
	if err != nil {
		log.Fatal(err)
	}
	provider, err := fcm.New(fcm.Config{Credentials: string(credentials), Channel: "messages"})
	if err != nil {
		log.Fatal(err)
	}
	res := provider.Send(context.Background(), beam.Notification{Title: "Ada", Body: "Lunch?"}, "registration-token")
	if res.Status == beam.Unregistered {
		log.Print("delete the token")
	}
}
