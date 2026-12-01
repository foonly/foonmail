package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/godbus/dbus/v5"
)

// NetworkManager's states (NMState) that matter here.
const (
	nmUnknown         = 0
	nmConnectedGlobal = 70 // full connectivity: the internet is reachable
)

const (
	nmName = "org.freedesktop.NetworkManager"
	nmPath = dbus.ObjectPath("/org/freedesktop/NetworkManager")
)

// minWakeGap spaces out the wakes the network causes. Each wake drops and
// remakes every IMAP connection, and anything on the system bus can send
// signals, so a flapping network (or a process faking one) mustn't turn
// into a login storm. The sync loops' own retries still connect in between.
const minWakeGap = 30 * time.Second

// networkUp says whether a NetworkManager state change means the internet
// just became reachable: started at boot without a network, after a
// captive portal login, or on joining a network after losing one.
func networkUp(prev, cur uint32) bool {
	return cur == nmConnectedGlobal && prev != nmConnectedGlobal
}

// watchNetwork calls wake each time NetworkManager reports that the
// internet became reachable, so the sync loops connect at once instead of
// at their next retry, which can be a minute away. Without NetworkManager
// on the system bus it does nothing, and the retries still connect.
func watchNetwork(ctx context.Context, wake func(), log *slog.Logger) {
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		log.Info("no system bus: not watching the network", "err", err)
		return
	}
	defer conn.Close()
	watchNetworkOn(ctx, conn, wake, minWakeGap, log)
}

// watchNetworkOn is watchNetwork on a given bus connection, waking at most
// once every gap.
func watchNetworkOn(ctx context.Context, conn *dbus.Conn, wake func(), gap time.Duration, log *slog.Logger) {
	// Any client on the system bus, of any user, may broadcast a signal
	// with NetworkManager's path and interface. Matching on the sender has
	// the bus deliver only those from the name's current owner.
	if err := conn.AddMatchSignal(
		dbus.WithMatchSender(nmName),
		dbus.WithMatchObjectPath(nmPath),
		dbus.WithMatchInterface(nmName),
		dbus.WithMatchMember("StateChanged"),
	); err != nil {
		log.Info("can't watch NetworkManager", "err", err)
		return
	}
	signals := make(chan *dbus.Signal, 8)
	conn.Signal(signals)
	defer conn.RemoveSignal(signals)

	var state uint32 = nmUnknown
	if v, err := conn.Object(nmName, nmPath).GetProperty(nmName + ".State"); err != nil {
		log.Info("NetworkManager isn't running yet; will watch if it starts", "err", err)
	} else if s, ok := v.Value().(uint32); ok {
		state = s
	}
	var lastWake time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case sig, ok := <-signals:
			if !ok {
				return
			}
			if sig.Name != nmName+".StateChanged" || sig.Path != nmPath || len(sig.Body) != 1 || !fromOwner(conn, sig) {
				continue
			}
			cur, ok := sig.Body[0].(uint32)
			if !ok {
				continue
			}
			if networkUp(state, cur) {
				if since := time.Since(lastWake); !lastWake.IsZero() && since < gap {
					log.Info("network is up again, leaving it to the retries", "since", since.Round(time.Second))
				} else {
					log.Info("network is up, reconnecting")
					lastWake = time.Now()
					wake()
				}
			}
			state = cur
		}
	}
}

// fromOwner checks that a signal came from NetworkManager itself, not a
// client merely using its interface: the match rule should already see to
// that, but signals from other rules on the connection arrive here too.
func fromOwner(conn *dbus.Conn, sig *dbus.Signal) bool {
	var owner string
	if err := conn.BusObject().Call("org.freedesktop.DBus.GetNameOwner", 0, nmName).Store(&owner); err != nil {
		return false
	}
	return sig.Sender == owner
}
