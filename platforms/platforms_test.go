package platforms

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/luminyra/beam"
	"github.com/luminyra/beam/apns"
	"github.com/luminyra/beam/fcm"
	"github.com/luminyra/beam/wns"
	"github.com/luminyra/veto"
)

func pemKey(t *testing.T, key any) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// hosts records the host of each request, and accepts them all.
type hosts []string

func (h *hosts) RoundTrip(r *http.Request) (*http.Response, error) {
	*h = append(*h, r.URL.Host)
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
}

func fullConfig(t *testing.T, client *http.Client) Config {
	t.Helper()
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rs, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	account, err := json.Marshal(map[string]string{
		"type": "service_account", "project_id": "chat", "private_key": pemKey(t, rs), "client_email": "push@chat.test",
	})
	if err != nil {
		t.Fatal(err)
	}
	apple := apns.Config{Topic: "com.example.chat", TeamID: "DEF123GHIJ", KeyID: "ABC123DEFG", Key: pemKey(t, ec), Client: client}
	return Config{
		APNs: &apple, APNsSandbox: &apple,
		FCM: &fcm.Config{Credentials: string(account)},
		WNS: &wns.Config{TenantID: "t", ClientID: "c", ClientSecret: "s"},
	}
}

func TestRouter(t *testing.T) {
	var asked hosts
	cfg := fullConfig(t, &http.Client{Transport: &asked})
	if !cfg.Configured() {
		t.Error("not configured")
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	router, err := cfg.Router()
	if err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(router.Senders)); !slices.Equal(got, []string{"apns", "apns_sandbox", "fcm", "wns"}) {
		t.Fatalf("senders %v", got)
	}
	// The same configuration serves both APNs environments, and is left as
	// it was.
	for _, provider := range []string{APNs, APNsSandbox} {
		if r := router.Send(t.Context(), beam.Notification{Title: "Hi"}, beam.Target{Provider: provider, Token: "00fc"})[0]; !r.OK() {
			t.Errorf("%s: %+v", provider, r)
		}
	}
	if !slices.Equal(asked, hosts{"api.push.apple.com", "api.sandbox.push.apple.com"}) {
		t.Errorf("asked %v", asked)
	}
	if cfg.APNsSandbox.Development {
		t.Error("Router changed the configuration")
	}
}

func TestUnusedServices(t *testing.T) {
	var none Config
	if none.Configured() || none.Validate() != nil {
		t.Error("the zero value uses a service")
	}
	if router, err := none.Router(); err != nil || len(router.Senders) != 0 {
		t.Errorf("%v %v", router, err)
	}
	router, err := Config{WNS: fullConfig(t, nil).WNS}.Router()
	if err != nil || len(router.Senders) != 1 || router.Senders[WNS] == nil {
		t.Errorf("%v %v", router, err)
	}
}

func TestMalformedServices(t *testing.T) {
	bad := Config{APNs: &apns.Config{}, APNsSandbox: &apns.Config{}, FCM: &fcm.Config{}, WNS: &wns.Config{}}
	invalid, ok := errors.AsType[*veto.Error](bad.Validate())
	if !ok {
		t.Fatal(bad.Validate())
	}
	var fields []string
	for _, v := range invalid.Violations {
		fields = append(fields, v.Field)
	}
	for _, want := range []string{"apns.topic", "apns_sandbox.topic", "fcm.credentials", "wns.client_id"} {
		if !slices.Contains(fields, want) {
			t.Errorf("no violation of %s in %v", want, fields)
		}
	}
	for name, cfg := range map[string]Config{
		APNs: {APNs: bad.APNs}, APNsSandbox: {APNsSandbox: bad.APNsSandbox}, FCM: {FCM: bad.FCM}, WNS: {WNS: bad.WNS},
	} {
		if router, err := cfg.Router(); router != nil || err == nil || !strings.HasPrefix(err.Error(), name+": ") {
			t.Errorf("%s: %v %v", name, router, err)
		}
	}
	if _, err := bad.Router(); err == nil || strings.Count(err.Error(), "invalid configuration") != 4 {
		t.Errorf("not every service reported: %v", err)
	}
}
