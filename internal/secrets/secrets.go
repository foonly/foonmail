// Package secrets keeps the servers' passwords in the Secret Service
// keyring (GNOME Keyring, KWallet, KeePassXC…): looking them up for the
// daemon, listing which are missing, and checking and storing new ones.
//
// A password is stored under service "foonmail/<host>" and the server's
// username. An SMTP server on another host than its account's IMAP server
// but with the same username, as with Gmail, uses the IMAP password when
// it has no entry of its own, so one entry does for both.
package secrets

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/zalando/go-keyring"

	"foonmail/internal/config"
)

// ErrMissing is returned when no password is stored for a server.
var ErrMissing = errors.New("no password in the keyring")

// ErrNoAnswer is returned when the keyring didn't answer in time, which
// mostly means it is locked and waiting for the user to unlock it.
var ErrNoAnswer = errors.New("the keyring didn't answer; is it locked?")

// keyringGet is keyring.Get, replaceable in tests. On a locked keyring it
// asks the user to unlock it and waits for the answer, however long.
var keyringGet = keyring.Get

// lookup is a keyring read in progress, shared by everyone wanting the
// same entry meanwhile, so a locked keyring asks to be unlocked once
// rather than once per retry.
type lookup struct {
	done chan struct{}
	p    string
	err  error
}

var (
	lookupsMu sync.Mutex
	lookups   = map[[2]string]*lookup{}
)

// get reads one server's own entry, giving up when ctx ends. The read
// itself goes on, and a later get for the entry waits for it instead of
// starting another.
func get(ctx context.Context, s config.Server) (string, error) {
	service, user := s.SecretService()
	key := [2]string{service, user}
	lookupsMu.Lock()
	l := lookups[key]
	if l == nil {
		l = &lookup{done: make(chan struct{})}
		lookups[key] = l
		go func() {
			l.p, l.err = keyringGet(service, user)
			lookupsMu.Lock()
			delete(lookups, key)
			lookupsMu.Unlock()
			close(l.done)
		}()
	}
	lookupsMu.Unlock()
	select {
	case <-l.done:
	case <-ctx.Done():
		return "", fmt.Errorf("%w (%s on %s): %w", ErrNoAnswer, s.Username, s.Host, ctx.Err())
	}
	if errors.Is(l.err, keyring.ErrNotFound) {
		return "", ErrMissing
	}
	return l.p, l.err
}

// Store saves a server's password in the keyring.
func Store(s config.Server, password string) error {
	service, user := s.SecretService()
	return keyring.Set(service, user, password)
}

// Lookup returns the password for a server of one of cfg's accounts,
// waiting as long as the keyring takes: on a locked keyring, until the
// user answers its unlock prompt. See LookupContext.
func Lookup(cfg *config.Config, s config.Server) (string, error) {
	return LookupContext(context.Background(), cfg, s)
}

// LookupContext is Lookup giving up with ErrNoAnswer when ctx ends, such
// as while the keyring waits to be unlocked.
func LookupContext(ctx context.Context, cfg *config.Config, s config.Server) (string, error) {
	p, err := get(ctx, s)
	if !errors.Is(err, ErrMissing) {
		return p, err
	}
	if imap, ok := sharedWith(cfg, s); ok {
		if p, err := get(ctx, imap); err == nil {
			return p, nil
		} else if errors.Is(err, ErrNoAnswer) {
			return "", err
		}
	}
	return "", fmt.Errorf("%w for %s on %s; run: foonmailctl passwords", ErrMissing, s.Username, s.Host)
}

// sharedWith finds the IMAP server whose password an SMTP server falls
// back to.
func sharedWith(cfg *config.Config, s config.Server) (config.Server, bool) {
	for _, a := range cfg.Accounts {
		if a.SMTP == s && a.IMAP.Host != s.Host && a.IMAP.Username == s.Username {
			return a.IMAP, true
		}
	}
	return config.Server{}, false
}

// State is whether a password is there.
type State int

const (
	Stored  State = iota // in the keyring
	Missing              // not in the keyring
	Shared               // an SMTP server using its account's IMAP password, stored or not
	Unknown              // the keyring couldn't be read
)

func (s State) String() string {
	return [...]string{"stored", "missing", "uses the IMAP password", "keyring error"}[s]
}

// Need is a password an account needs.
type Need struct {
	Account string
	Role    string // "IMAP" or "SMTP"
	Server  config.Server
	State   State
	Err     error // for Unknown
}

// Needs lists the passwords cfg's accounts need, each keyring entry once:
// an SMTP server on the IMAP host with the IMAP username shares its entry
// and isn't listed.
func Needs(cfg *config.Config) []Need {
	var out []Need
	seen := map[[2]string]bool{}
	add := func(account, role string, s config.Server) {
		service, user := s.SecretService()
		if seen[[2]string{service, user}] {
			return
		}
		seen[[2]string{service, user}] = true
		n := Need{Account: account, Role: role, Server: s}
		switch _, err := get(context.Background(), s); {
		case err == nil:
			n.State = Stored
		case errors.Is(err, ErrMissing):
			n.State = Missing
			if _, ok := sharedWith(cfg, s); ok && role == "SMTP" {
				n.State = Shared // listed with its IMAP server, which may be missing
			}
		default:
			n.State, n.Err = Unknown, err
		}
		out = append(out, n)
	}
	for _, a := range cfg.Accounts {
		add(a.Name, "IMAP", a.IMAP)
	}
	for _, a := range cfg.Accounts {
		add(a.Name, "SMTP", a.SMTP)
	}
	return out
}
