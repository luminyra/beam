// Package platforms opens a [beam.Router] from the configuration of the
// push services of one app: APNs, its sandbox, FCM and WNS, each optional.
//
// It imports every provider. A service that sends through one of them needs
// only that provider's package and beam itself.
package platforms

import (
	"errors"
	"fmt"

	"github.com/luminyra/beam"
	"github.com/luminyra/beam/apns"
	"github.com/luminyra/beam/fcm"
	"github.com/luminyra/beam/wns"
	"github.com/luminyra/veto"
)

// The provider names of the senders a [Config] opens, for [beam.Target].
const (
	APNs        = "apns"
	APNsSandbox = "apns_sandbox"
	FCM         = "fcm"
	WNS         = "wns"
)

// Config configures the push services of an app. A nil one is not used, and
// the zero value uses none. Embed it, or nest it, in the configuration of
// the app: its tags let TOML and JSON decoders fill it. It has no env tags,
// since github.com/luminyra/conf reads no environment into a pointer.
type Config struct {
	// APNs sends to the tokens of apps signed for production.
	APNs *apns.Config `toml:"apns" json:"apns,omitempty"`
	// APNsSandbox sends to the tokens of apps signed with a development
	// profile. It uses the sandbox server whatever its Development says.
	APNsSandbox *apns.Config `toml:"apns_sandbox" json:"apns_sandbox,omitempty"`
	// FCM sends to Android and other Firebase clients.
	FCM *fcm.Config `toml:"fcm" json:"fcm,omitempty"`
	// WNS sends to Windows apps.
	WNS *wns.Config `toml:"wns" json:"wns,omitempty"`
}

// Configured reports whether cfg uses any push service.
func (cfg Config) Configured() bool { return cfg != Config{} }

// Validate reports every malformed setting of the services in use, by field,
// such as apns.topic. Router applies the same checks.
func (cfg Config) Validate() error {
	return veto.All(
		veto.Field(APNs, cfg.APNs, veto.Optional(apns.Config.Validate)),
		veto.Field(APNsSandbox, cfg.APNsSandbox, veto.Optional(apns.Config.Validate)),
		veto.Field(FCM, cfg.FCM, veto.Optional(fcm.Config.Validate)),
		veto.Field(WNS, cfg.WNS, veto.Optional(wns.Config.Validate)),
	)
}

// Router returns a router with a sender for each service in use, by the
// names APNs, APNsSandbox, FCM and WNS, or every error of the services that
// cannot be opened. Set the router's other fields, or add senders such as
// one for PushKit tokens, before the first Send.
func (cfg Config) Router() (*beam.Router, error) {
	if cfg.APNsSandbox != nil {
		sandbox := *cfg.APNsSandbox
		sandbox.Development = true
		cfg.APNsSandbox = &sandbox
	}
	senders := map[string]beam.Sender{}
	if err := errors.Join(
		open(senders, APNs, cfg.APNs, apns.New),
		open(senders, APNsSandbox, cfg.APNsSandbox, apns.New),
		open(senders, FCM, cfg.FCM, fcm.New),
		open(senders, WNS, cfg.WNS, wns.New),
	); err != nil {
		return nil, err
	}
	return &beam.Router{Senders: senders}, nil
}

// open adds the sender that newSender makes of cfg, unless cfg is nil.
func open[C any, S beam.Sender](senders map[string]beam.Sender, name string, cfg *C, newSender func(C) (S, error)) error {
	if cfg == nil {
		return nil
	}
	s, err := newSender(*cfg)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	senders[name] = s
	return nil
}
