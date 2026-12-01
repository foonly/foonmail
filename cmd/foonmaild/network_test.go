package main

import (
	"context"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"foonmail/internal/dbustest"
)

func TestNetworkUp(t *testing.T) {
	for _, c := range []struct {
		prev, cur uint32
		want      bool
	}{
		{20, 70, true},  // disconnected → online
		{0, 70, true},   // unknown at start → online
		{60, 70, true},  // after a captive portal login
		{40, 60, false}, // connected, but the internet isn't reachable yet
		{70, 70, false}, // nothing changed
		{70, 50, false}, // going down
	} {
		if got := networkUp(c.prev, c.cur); got != c.want {
			t.Errorf("networkUp(%d, %d) = %v, want %v", c.prev, c.cur, got, c.want)
		}
	}
}

// fakeNM answers NetworkManager's State property and says when it was
// asked, which watchNetworkOn does once it listens for signals.
type fakeNM struct {
	state uint32
	asked chan struct{}
}

func (n *fakeNM) Get(iface, name string) (dbus.Variant, *dbus.Error) {
	select {
	case n.asked <- struct{}{}:
	default:
	}
	return dbus.MakeVariant(n.state), nil
}

func startNetworkWatch(t *testing.T, gap time.Duration) (nm, other *dbus.Conn, wakes *atomic.Int32) {
	t.Helper()
	bus := dbustest.Start(t)
	nm, other = bus.Conn(), bus.Conn()
	fake := &fakeNM{state: 20, asked: make(chan struct{}, 1)}
	if err := nm.Export(fake, nmPath, "org.freedesktop.DBus.Properties"); err != nil {
		t.Fatal(err)
	}
	if _, err := nm.RequestName(nmName, dbus.NameFlagDoNotQueue); err != nil {
		t.Fatal(err)
	}
	wakes = &atomic.Int32{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchNetworkOn(ctx, bus.Conn(), func() { wakes.Add(1) }, gap, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case <-fake.asked:
	case <-time.After(5 * time.Second):
		t.Fatal("the watcher never read the state")
	}
	return nm, other, wakes
}

func emitStates(t *testing.T, c *dbus.Conn, states ...uint32) {
	t.Helper()
	for _, s := range states {
		if err := c.Emit(nmPath, nmName+".StateChanged", s); err != nil {
			t.Fatal(err)
		}
	}
	// A round trip on the same connection: the bus has routed the signals.
	if err := c.BusObject().Call("org.freedesktop.DBus.Peer.Ping", 0).Err; err != nil {
		t.Fatal(err)
	}
}

func waitWakes(t *testing.T, wakes *atomic.Int32, want int32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for wakes.Load() < want && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond) // and no more than that
	if got := wakes.Load(); got != want {
		t.Fatalf("%d wakes, want %d", got, want)
	}
}

// Anyone on the system bus can send a signal that looks like
// NetworkManager's; only NetworkManager's own may wake the sync loops.
func TestNetworkIgnoresSignalsFromOthers(t *testing.T) {
	nm, other, wakes := startNetworkWatch(t, 0)
	emitStates(t, other, 20, 70, 20, 70)
	emitStates(t, nm, 50, 70)
	waitWakes(t, wakes, 1)
}

func TestNetworkWakesAreSpacedOut(t *testing.T) {
	nm, _, wakes := startNetworkWatch(t, time.Hour)
	emitStates(t, nm, 70, 20, 70, 20, 70)
	waitWakes(t, wakes, 1)
}
