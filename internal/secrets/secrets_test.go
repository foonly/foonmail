package secrets

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zalando/go-keyring"

	"foonmail/internal/config"
)

func gmailAndHome() *config.Config {
	return &config.Config{Accounts: []config.Account{
		{
			Name: "home",
			IMAP: config.Server{Host: "mail.example.org", Port: 993, Username: "me"},
			SMTP: config.Server{Host: "mail.example.org", Port: 465, Username: "me"},
		},
		{
			Name: "gmail",
			IMAP: config.Server{Host: "imap.gmail.com", Port: 993, Username: "kim@gmail.com"},
			SMTP: config.Server{Host: "smtp.gmail.com", Port: 465, Username: "kim@gmail.com"},
		},
	}}
}

// Gmail's SMTP host differs from its IMAP host; one keyring entry does.
func TestSMTPUsesIMAPPassword(t *testing.T) {
	keyring.MockInit()
	cfg := gmailAndHome()
	gmail := cfg.Accounts[1]
	if _, err := Lookup(cfg, gmail.SMTP); !errors.Is(err, ErrMissing) {
		t.Fatalf("before storing: %v", err)
	}
	Store(gmail.IMAP, "app-password")
	if p, err := Lookup(cfg, gmail.SMTP); err != nil || p != "app-password" {
		t.Errorf("SMTP password = %q, %v", p, err)
	}
	// Its own entry wins.
	Store(gmail.SMTP, "smtp-only")
	if p, _ := Lookup(cfg, gmail.SMTP); p != "smtp-only" {
		t.Errorf("SMTP password = %q", p)
	}
}

func TestNeeds(t *testing.T) {
	keyring.MockInit()
	cfg := gmailAndHome()
	describe := func() string {
		var s string
		for _, n := range Needs(cfg) {
			s += n.Account + " " + n.Role + " " + n.State.String() + "; "
		}
		return s
	}
	// home's SMTP is the same entry as its IMAP, so it isn't listed.
	if got, want := describe(), "home IMAP missing; gmail IMAP missing; gmail SMTP uses the IMAP password; "; got != want {
		t.Errorf("nothing stored:\n got %s\nwant %s", got, want)
	}
	Store(cfg.Accounts[0].IMAP, "x")
	Store(cfg.Accounts[1].IMAP, "y")
	if got, want := describe(), "home IMAP stored; gmail IMAP stored; gmail SMTP uses the IMAP password; "; got != want {
		t.Errorf("stored:\n got %s\nwant %s", got, want)
	}
}

// A locked keyring waits for the user to unlock it. A lookup gives up when
// its context ends, and retries meanwhile wait for the same read rather
// than each asking the user again.
func TestLookupGivesUpOnLockedKeyring(t *testing.T) {
	unlock := make(chan struct{})
	var reads atomic.Int32
	keyringGet = func(service, user string) (string, error) {
		reads.Add(1)
		<-unlock
		return "secret", nil
	}
	t.Cleanup(func() { keyringGet = keyring.Get })
	cfg := gmailAndHome()
	home := cfg.Accounts[0].IMAP

	for range 3 {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		_, err := LookupContext(ctx, cfg, home)
		cancel()
		if !errors.Is(err, ErrNoAnswer) {
			t.Fatalf("while locked: err = %v", err)
		}
	}
	if n := reads.Load(); n != 1 {
		t.Errorf("%d keyring reads while locked, want 1", n)
	}
	close(unlock)
	if p, err := LookupContext(context.Background(), cfg, home); err != nil || p != "secret" {
		t.Errorf("after unlocking: %q, %v", p, err)
	}
}
