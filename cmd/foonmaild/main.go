// Command foonmaild is the foonmail daemon. It keeps the mail cache in step
// with every configured account and reports new mail.
//
// The tray icon and desktop notifications ride on the session bus (see
// connectDesktop); without a bus the daemon still syncs.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/godbus/dbus/v5"

	"foonmail/internal/cache"
	"foonmail/internal/config"
	"foonmail/internal/imapsync"
	"foonmail/internal/outbox"
	"foonmail/internal/rpc"
	"foonmail/internal/secrets"
	"foonmail/internal/tray"
	"foonmail/internal/version"
)

func main() {
	defaultPath, _ := config.Path()
	configPath := flag.String("config", defaultPath, "configuration file")
	verbose := flag.Bool("v", false, "log debug messages")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println("foonmaild", version.String())
		return
	}

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	if err := run(*configPath, log); err != nil {
		fmt.Fprintln(os.Stderr, "foonmaild:", err)
		if errors.Is(err, errLocked) {
			os.Exit(3) // the systemd unit doesn't restart on this
		}
		os.Exit(1)
	}
}

func run(configPath string, log *slog.Logger) error {
	cfg, err := config.Load(configPath)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("no configuration at %s; copy config.example.toml there and edit it", configPath)
	}
	if err != nil {
		return err
	}

	lock, err := acquireLock(cfg.CacheDir)
	if err != nil {
		return err
	}
	defer lock.Close()

	db, err := cache.Open(filepath.Join(cfg.CacheDir, "mail.db"))
	if err != nil {
		return err
	}
	defer db.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	waker := &imapsync.Waker{}

	h, err := newHub(ctx, cfg, db, nil, nil, log)
	if err != nil {
		return err
	}
	var syncers []*imapsync.Syncer
	copies := copier{}
	backends := map[int64]backend{}
	for i := range cfg.Accounts {
		acct := &cfg.Accounts[i]
		s, err := imapsync.New(ctx, imapsync.Options{
			Account:  acct,
			DB:       db,
			Log:      log,
			Password: passwords(ctx, cfg),
			Notify:   h.notify,
		})
		if err != nil {
			return fmt.Errorf("account %s: %w", acct.Name, err)
		}
		syncers = append(syncers, s)
		backends[s.AccountID()] = s
		copies[acct.Name] = s
	}

	// The outbox lives in the data directory: unsent mail can't be rebuilt
	// from the server. Without it the daemon still syncs.
	sender := &outbox.SMTP{Password: passwords(ctx, cfg)}
	ob, err := outbox.Open(outbox.Options{
		DataDir:  cfg.DataDir,
		Accounts: cfg.Accounts,
		Sender:   sender,
		Copier:   copies,
		Notify:   h.notifyOutbox,
		Delay:    cfg.UndoDelay,
		Log:      log,
	})
	if err != nil {
		log.Error("the outbox can't be opened: sending is off", "err", err)
	} else {
		defer ob.Close()
		sender.OnSizeLimit = ob.RememberSizeLimit
		h.outbox = ob
	}

	var svc *service
	// The session bus carries the tray, notifications and the GUI's
	// interface. Without it the daemon still syncs.
	if conn, err := dbus.ConnectSessionBus(); err != nil {
		log.Warn("no session bus: running without tray, notifications and GUI interface", "err", err)
	} else {
		defer conn.Close()
		closeDesktop := connectDesktop(h, conn, waker.Wake, log)
		defer closeDesktop()
		var api outboxAPI // a nil *Outbox would be a non-nil interface
		if ob != nil {
			api = ob
		}
		svc, err = exportService(conn, db, backends, api, h, waker.Wake,
			&sieveFilters{cfg: cfg, password: passwords(ctx, cfg)}, log)
		if err != nil {
			return err
		}
		svc.ctx = ctx
		h.signals = svc
	}
	var wg sync.WaitGroup
	// Warn about missing passwords up front, but keep going: the keyring may
	// still be locked at login, waiting for the user, and the sync loops
	// retry. Aside, so that wait doesn't hold up taking the bus name.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range cfg.Accounts {
			if _, err := passwords(ctx, cfg)(cfg.Accounts[i].IMAP); err != nil {
				log.Warn("password not available yet", "account", cfg.Accounts[i].Name, "err", err)
			}
		}
	}()
	wg.Add(3)
	go func() {
		defer wg.Done()
		waker.Watch(ctx, log)
	}()
	go func() {
		defer wg.Done()
		watchNetwork(ctx, waker.Wake, log)
	}()
	go func() {
		defer wg.Done()
		h.run(ctx)
	}()

	if ob != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ob.Run(ctx)
		}()
	}
	for _, s := range syncers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.Run(ctx, waker.Subscribe(), waker.Subscribe())
		}()
	}
	log.Info("foonmaild started", "version", version.String(), "accounts", len(cfg.Accounts), "cache", cfg.CacheDir)
	<-ctx.Done()
	log.Info("shutting down")
	if svc != nil {
		svc.close()
	}
	wg.Wait()
	return nil
}

// connectDesktop attaches the tray icon and notifications to the hub. The
// daemon still syncs without them, for example on a desktop with no tray.
// It must run before h.run starts.
// syncNow is the tray menu's Sync now.
func connectDesktop(h *hub, conn *dbus.Conn, syncNow func(), log *slog.Logger) (closeDesktop func()) {
	h.notifier = &lazyNotifier{conn: conn, log: log}
	h.gui = rpc.NewGUIClient(conn)
	t, err := tray.New(conn, "foonmail", tray.State{Status: tray.Active, IconName: "mail-read", Tooltip: "foonmail"},
		h.activate, []tray.MenuItem{
			{Label: "Open foonmail", Do: h.activate},
			{Label: "Sync now", Do: func() {
				log.Info("sync requested from the tray")
				syncNow()
			}},
		}, log)
	if err != nil {
		log.Warn("no tray icon", "err", err)
	} else {
		h.tray = t
	}
	return func() {
		if t != nil {
			t.Close()
		}
	}
}

// keyringTimeout bounds a password lookup. A locked keyring waits for the
// user to unlock it; the caller retries later meanwhile, joining the same
// unlock prompt rather than opening another.
const keyringTimeout = 30 * time.Second

// passwords reads servers' passwords from the keyring, giving up after
// keyringTimeout or when ctx (the daemon's lifetime) ends.
func passwords(ctx context.Context, cfg *config.Config) func(config.Server) (string, error) {
	return func(s config.Server) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, keyringTimeout)
		defer cancel()
		return secrets.LookupContext(ctx, cfg, s)
	}
}
