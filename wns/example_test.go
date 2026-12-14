package wns_test

import (
	"context"
	"log"

	"github.com/luminyra/beam"
	"github.com/luminyra/beam/wns"
)

// Send a toast to a Windows App SDK app registered in Microsoft Entra ID.
func Example() {
	provider, err := wns.New(wns.Config{
		TenantID:     "00000000-0000-0000-0000-000000000000",
		ClientID:     "11111111-1111-1111-1111-111111111111",
		ClientSecret: "client-secret",
	})
	if err != nil {
		log.Fatal(err)
	}
	channel := "https://wns2-by3p.notify.windows.com/?token=AwYAAABa5cJ3…"
	res := provider.Send(context.Background(), beam.Notification{Title: "Ada", Body: "Lunch?"}, channel)
	if res.Status == beam.Unregistered {
		log.Print("delete the channel URI")
	}
}

// A UWP app registered in Partner Center authenticates with its package SID.
func Example_legacy() {
	provider, err := wns.New(wns.Config{
		ClientID:     "ms-app://S-1-15-2-…",
		ClientSecret: "package-secret",
		TokenURL:     wns.LegacyTokenURL,
		Scope:        wns.LegacyScope,
	})
	if err != nil {
		log.Fatal(err)
	}
	_ = provider
}
