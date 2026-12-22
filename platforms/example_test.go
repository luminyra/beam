package platforms_test

import (
	"fmt"

	"github.com/luminyra/beam/platforms"
	"github.com/luminyra/beam/wns"
)

// An app's configuration lists the push services it uses.
func Example() {
	push := platforms.Config{
		WNS: &wns.Config{TenantID: "tenant", ClientID: "client", ClientSecret: "secret"},
	}
	router, err := push.Router()
	if err != nil {
		fmt.Println(err)
		return
	}
	for name := range router.Senders {
		fmt.Println(name)
	}
	// Output: wns
}

func ExampleConfig_Validate() {
	push := platforms.Config{WNS: &wns.Config{TenantID: "tenant", ClientID: "client"}}
	fmt.Println(push.Validate())
	// Output: wns.client_secret is required
}
