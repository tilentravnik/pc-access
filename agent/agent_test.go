package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	broker "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/hooks/auth"
	"github.com/mochi-mqtt/server/v2/listeners"
)

type fakeAccount struct {
	mu      sync.Mutex
	enabled bool
	kicks   int
	fail    error
}

func (f *fakeAccount) Enabled() (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.enabled, nil
}
func (f *fakeAccount) SetEnabled(v bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.enabled = v
	return nil
}
func (f *fakeAccount) EndSessions() error { f.mu.Lock(); defer f.mu.Unlock(); f.kicks++; return nil }
func (f *fakeAccount) get() (bool, int)   { f.mu.Lock(); defer f.mu.Unlock(); return f.enabled, f.kicks }

// ha stands in for Home Assistant: it records retained state and flips the switch.
type ha struct {
	cl   mqtt.Client
	mu   sync.Mutex
	seen map[string]string
}

func (h *ha) get(t string) string     { h.mu.Lock(); defer h.mu.Unlock(); return h.seen[t] }
func (h *ha) flip(c Config, p string) { h.cl.Publish(c.commandTopic(), 1, true, p).Wait() }

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for: %s", what)
}

func setup(t *testing.T) (Config, *ha) {
	enforceEvery, seedAfter = 50*time.Millisecond, 200*time.Millisecond
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	s := broker.New(&broker.Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	s.AddHook(new(auth.AllowHook), nil)
	if err := s.AddListener(listeners.NewTCP(listeners.Config{ID: "t", Address: addr})); err != nil {
		t.Fatal(err)
	}
	go s.Serve()
	t.Cleanup(func() { s.Close() })
	c := Config{Broker: "tcp://" + addr, ID: "test", DeviceName: "Test computer"}
	h := &ha{seen: map[string]string{}}
	o := mqtt.NewClientOptions().AddBroker(c.Broker).SetClientID("ha").SetConnectRetry(true).SetConnectRetryInterval(50 * time.Millisecond)
	h.cl = mqtt.NewClient(o)
	if tk := h.cl.Connect(); tk.Wait() && tk.Error() != nil {
		t.Fatal(tk.Error())
	}
	h.cl.Subscribe("#", 1, func(_ mqtt.Client, m mqtt.Message) {
		h.mu.Lock()
		h.seen[m.Topic()] = string(m.Payload())
		h.mu.Unlock()
	}).Wait()
	t.Cleanup(func() { h.cl.Disconnect(10) })
	return c, h
}

func start(t *testing.T, c Config, a Account) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { Run(ctx, c, a); close(done) }()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	return stop
}

func TestBlockAndAllow(t *testing.T) {
	c, h := setup(t)
	a := &fakeAccount{enabled: true}
	stop := start(t, c, a)
	eventually(t, "first run shows ON", func() bool {
		return h.get(c.commandTopic()) == "ON" && h.get(c.statusTopic()) == "allowed" && h.get(c.onlineTopic()) == "online" && h.get(c.switchConfig()) != ""
	})
	if _, k := a.get(); k != 0 {
		t.Fatal("kicked while allowed")
	}
	h.flip(c, "OFF")
	eventually(t, "blocked, and kicked repeatedly", func() bool { e, k := a.get(); return !e && k > 2 && h.get(c.statusTopic()) == "blocked" })
	a.mu.Lock()
	a.enabled = true // someone re-enables it by hand
	a.mu.Unlock()
	eventually(t, "blocked again", func() bool { e, _ := a.get(); return !e })
	h.flip(c, "ON")
	eventually(t, "allowed", func() bool { e, _ := a.get(); return e && h.get(c.statusTopic()) == "allowed" })
	stop()
	eventually(t, "offline", func() bool { return h.get(c.onlineTopic()) == "offline" })
}

func TestFlippedWhilePCWasOff(t *testing.T) {
	c, h := setup(t)
	h.flip(c, "OFF")
	a := &fakeAccount{enabled: true}
	start(t, c, a)
	eventually(t, "blocked at boot", func() bool { e, _ := a.get(); return !e })
	time.Sleep(400 * time.Millisecond)
	if h.get(c.commandTopic()) != "OFF" {
		t.Fatal("agent overwrote the switch")
	}
}

func TestBrokerDownKeepsBlock(t *testing.T) {
	enforceEvery = 50 * time.Millisecond
	a := &fakeAccount{enabled: false}
	start(t, Config{Broker: "tcp://127.0.0.1:1", ID: "x"}, a)
	time.Sleep(300 * time.Millisecond)
	if e, k := a.get(); e || k == 0 {
		t.Fatal("block not kept without broker")
	}
}

func TestFailureIsReported(t *testing.T) {
	c, h := setup(t)
	start(t, c, &fakeAccount{enabled: true, fail: errors.New("denied")})
	eventually(t, "online", func() bool { return h.get(c.statusTopic()) == "allowed" })
	h.flip(c, "OFF")
	eventually(t, "error status", func() bool { return h.get(c.statusTopic()) == "error" })
}

func TestRemoveFromHA(t *testing.T) {
	c, h := setup(t)
	stop := start(t, c, &fakeAccount{enabled: true})
	eventually(t, "seeded", func() bool { return h.get(c.commandTopic()) == "ON" })
	stop()
	if err := c.RemoveFromHA(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "cleared", func() bool { return h.get(c.switchConfig()) == "" && h.get(c.commandTopic()) == "" })
}
