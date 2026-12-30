// Package agent keeps a user account in the state chosen in Home Assistant.
//
// The switch in Home Assistant holds the wish, as a retained MQTT message, so it
// can be flipped while the PC is off. A separate status sensor reports what the
// PC has actually done.
package agent

import (
	"context"
	"encoding/json"
	"log"
	"strings"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// Account is the user account being controlled.
type Account interface {
	Enabled() (bool, error)
	SetEnabled(bool) error
	// EndSessions throws the user off the PC. It must be safe to call repeatedly.
	EndSessions() error
}

type Config struct {
	Broker     string `json:"broker"` // e.g. tcp://homeassistant.local:1883
	Username   string `json:"mqtt_username"`
	Password   string `json:"mqtt_password"`
	ID         string `json:"id"` // unique, topic-safe
	DeviceName string `json:"device_name"`
	User       string `json:"windows_user"`
	SignOut    bool   `json:"sign_out"` // sign out instead of lock
}

func (c Config) commandTopic() string { return "pcaccess/" + c.ID + "/access" }
func (c Config) statusTopic() string  { return "pcaccess/" + c.ID + "/status" }
func (c Config) onlineTopic() string  { return "pcaccess/" + c.ID + "/online" }
func (c Config) switchConfig() string { return "homeassistant/switch/" + c.ID + "/access/config" }
func (c Config) sensorConfig() string { return "homeassistant/sensor/" + c.ID + "/status/config" }

// Slug makes a string safe for MQTT topics and discovery IDs.
func Slug(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r
		}
		return '_'
	}, strings.ToLower(s))
}

func (c Config) discovery() map[string]any {
	device := map[string]any{
		"identifiers":  []string{"pcaccess_" + c.ID},
		"name":         c.DeviceName,
		"manufacturer": "PC Access",
	}
	return map[string]any{
		c.switchConfig(): map[string]any{
			"name":          "Access",
			"unique_id":     "pcaccess_" + c.ID + "_access",
			"icon":          "mdi:desktop-tower-monitor",
			"command_topic": c.commandTopic(),
			"state_topic":   c.commandTopic(), // shows the wish, even when the PC is off
			"retain":        true,
			"qos":           1,
			"device":        device,
		},
		c.sensorConfig(): map[string]any{
			"name":               "Status",
			"unique_id":          "pcaccess_" + c.ID + "_status",
			"icon":               "mdi:account-lock",
			"device_class":       "enum",
			"options":            []string{"allowed", "blocked", "error"},
			"state_topic":        c.statusTopic(),
			"availability_topic": c.onlineTopic(),
			"device":             device,
		},
	}
}

func (c Config) clientOptions(suffix string) *mqtt.ClientOptions {
	return mqtt.NewClientOptions().AddBroker(c.Broker).
		SetClientID("pcaccess-" + c.ID + suffix).
		SetUsername(c.Username).SetPassword(c.Password).
		SetConnectTimeout(10 * time.Second)
}

// withClient runs fn on a short-lived connection.
func (c Config) withClient(fn func(mqtt.Client) error) error {
	cl := mqtt.NewClient(c.clientOptions("-setup"))
	if t := cl.Connect(); t.Wait() && t.Error() != nil {
		return t.Error()
	}
	defer cl.Disconnect(250)
	return fn(cl)
}

// TestConnection checks broker address and login.
func (c Config) TestConnection() error {
	return c.withClient(func(mqtt.Client) error { return nil })
}

// RemoveFromHA clears every retained message, which deletes the HA entities.
func (c Config) RemoveFromHA() error {
	return c.withClient(func(cl mqtt.Client) error {
		for _, topic := range []string{c.switchConfig(), c.sensorConfig(), c.commandTopic(), c.statusTopic(), c.onlineTopic()} {
			t := cl.Publish(topic, 1, true, "")
			if !t.WaitTimeout(5 * time.Second) {
				return context.DeadlineExceeded
			}
			if t.Error() != nil {
				return t.Error()
			}
		}
		return nil
	})
}

// Timing, shortened in tests.
var (
	enforceEvery = 5 * time.Second
	seedAfter    = 3 * time.Second
)

// Run enforces the switch until ctx ends. The broker may be unreachable: the
// account then simply stays as it was last set.
func Run(ctx context.Context, cfg Config, acc Account) {
	commands := make(chan bool, 16)
	connected := make(chan struct{}, 1)

	opts := cfg.clientOptions("").
		SetConnectRetry(true).SetConnectRetryInterval(10*time.Second).
		SetMaxReconnectInterval(30*time.Second).
		SetKeepAlive(20*time.Second).
		SetWill(cfg.onlineTopic(), "offline", 1, true)
	opts.SetConnectionLostHandler(func(_ mqtt.Client, err error) { log.Printf("MQTT connection lost: %v", err) })
	opts.SetOnConnectHandler(func(cl mqtt.Client) {
		log.Print("MQTT connected")
		cl.Subscribe(cfg.commandTopic(), 1, func(_ mqtt.Client, m mqtt.Message) {
			var allow bool
			switch string(m.Payload()) {
			case "ON":
				allow = true
			case "OFF":
			default:
				return
			}
			select {
			case commands <- allow:
			case <-ctx.Done():
			}
		})
		select {
		case connected <- struct{}{}:
		default:
		}
	})
	cl := mqtt.NewClient(opts)
	cl.Connect()
	defer func() {
		if cl.IsConnectionOpen() {
			cl.Publish(cfg.onlineTopic(), 1, true, "offline").WaitTimeout(2 * time.Second)
		}
		cl.Disconnect(250)
	}()

	// Until Home Assistant says otherwise, keep whatever the account is now.
	allow, err := acc.Enabled()
	known := err == nil
	if err != nil {
		log.Printf("cannot read account: %v", err)
	}
	status := ""
	lastErr := ""

	enforce := func(force bool) {
		if !known {
			if allow, err = acc.Enabled(); err == nil {
				known = true
			}
		}
		if err = nil; known {
			err = apply(acc, allow)
		}
		next := "allowed"
		switch {
		case err != nil || !known:
			next = "error"
		case !allow:
			next = "blocked"
		}
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		if msg != lastErr && msg != "" {
			log.Printf("error: %s", msg)
		}
		lastErr = msg
		if next != status {
			log.Printf("status: %s", next)
		}
		if (next != status || force) && cl.IsConnectionOpen() {
			cl.Publish(cfg.statusTopic(), 1, true, next)
		}
		status = next
	}

	tick := time.NewTicker(enforceEvery)
	defer tick.Stop()
	var seed <-chan time.Time
	enforce(false)
	for {
		select {
		case <-ctx.Done():
			return
		case allow = <-commands:
			known = true
			seed = nil
			enforce(false)
		case <-connected:
			for topic, payload := range cfg.discovery() {
				b, _ := json.Marshal(payload)
				cl.Publish(topic, 1, true, b)
			}
			cl.Publish(cfg.onlineTopic(), 1, true, "online")
			enforce(true)
			seed = time.After(seedAfter)
		case <-seed:
			// No stored switch position on the broker (first run): publish ours.
			seed = nil
			if known {
				p := "OFF"
				if allow {
					p = "ON"
				}
				cl.Publish(cfg.commandTopic(), 1, true, p)
			}
		case <-tick.C:
			enforce(false)
		}
	}
}

func apply(acc Account, allow bool) error {
	enabled, err := acc.Enabled()
	if err != nil {
		return err
	}
	if enabled != allow {
		if err := acc.SetEnabled(allow); err != nil {
			return err
		}
	}
	if !allow {
		// Disabling an account does not end a running session, so do that too.
		return acc.EndSessions()
	}
	return nil
}
