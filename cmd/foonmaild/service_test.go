package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"foonmail/internal/cache"
	"foonmail/internal/config"
	"foonmail/internal/dbustest"
	"foonmail/internal/imapsync"
	"foonmail/internal/rpc"
	"foonmail/internal/sieve"
)

type fakeBackend struct {
	mu    sync.Mutex
	calls []string
	err   error
}

func (b *fakeBackend) record(s string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, s)
	return b.err
}

func (b *fakeBackend) setErr(err error) {
	b.mu.Lock()
	b.err = err
	b.mu.Unlock()
}

func (b *fakeBackend) recorded() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.calls)
}

func (b *fakeBackend) SyncFolder(_ context.Context, folderID int64) error {
	return b.record("sync")
}

func (b *fakeBackend) FetchBody(_ context.Context, folderID int64, uid uint32) (int64, error) {
	if err := b.record("fetch"); err != nil {
		return 0, err
	}
	return 1000 + int64(uid), nil
}

func (b *fakeBackend) FetchBodies(_ context.Context, folderID int64, uids []uint32) error {
	return b.record("fetch bodies")
}

func (b *fakeBackend) DeleteMessages(_ context.Context, folderID int64, uids []uint32) error {
	return b.record("delete")
}

func (b *fakeBackend) MoveMessages(_ context.Context, folderID int64, uids []uint32, dest int64) error {
	return b.record("move")
}

func (b *fakeBackend) AppendDraft(_ context.Context, raw []byte) error {
	return b.record("draft")
}

func (b *fakeBackend) CreateFolder(_ context.Context, name string) (int64, error) {
	return 77, b.record("create " + name)
}

func (b *fakeBackend) DeleteFolder(_ context.Context, folderID int64) error {
	return b.record(fmt.Sprint("delete folder ", folderID))
}

func (b *fakeBackend) Search(ctx context.Context, words []string, report func(imapsync.SearchEvent)) error {
	if err := b.record("search " + strings.Join(words, " ")); err != nil {
		return err
	}
	report(imapsync.Progress{FolderID: 5, Folder: "INBOX", N: 1, Of: 2})
	report(imapsync.Found{FolderID: 5, UIDs: []uint32{1, 2}})
	report(imapsync.Skipped{FolderID: 6, Folder: "Archive", Reason: "no answer in 30s"})
	report(imapsync.Found{FolderID: 6, UIDs: []uint32{9}, InBody: true})
	return nil
}

func (b *fakeBackend) SetFlags(_ context.Context, folderID int64, uids []uint32, add, remove []string) error {
	if !slices.Equal(uids, []uint32{3, 4}) || !slices.Equal(add, []string{`\Seen`}) || len(remove) != 0 {
		return errors.New("unexpected SetFlags arguments")
	}
	return b.record("flags")
}

type serviceEnv struct {
	t       *testing.T
	client  *rpc.Client
	backend *fakeBackend
	outbox  *fakeOutbox
	hub     *hub
	svc     *service
	inbox   int64
	bus     *dbustest.Bus
	woken   chan struct{} // Sync was called
}

func newServiceEnv(t *testing.T) *serviceEnv {
	t.Helper()
	bus := dbustest.Start(t)
	db, err := cache.Open(filepath.Join(t.TempDir(), "mail.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	details := true
	cfg := &config.Config{Accounts: []config.Account{{Name: "home", Email: "me@example.org", NotifyDetails: &details}}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h, err := newHub(ctx, cfg, db, nil, nil, log)
	if err != nil {
		t.Fatal(err)
	}
	h.delay = 10 * time.Millisecond
	acct, _ := db.EnsureAccount(ctx, "home")
	b := &fakeBackend{}
	fo := &fakeOutbox{}
	woken := make(chan struct{}, 1)
	fl := &fakeFilters{scripts: map[string]string{}}
	svc, err := exportService(bus.Conn(), db, map[int64]backend{acct: b}, fo, h,
		func() { woken <- struct{}{} }, fl, log)
	if err != nil {
		t.Fatal(err)
	}
	h.signals = svc
	go h.run(ctx)
	return &serviceEnv{t: t, client: rpc.NewClient(bus.Conn()), backend: b, outbox: fo, hub: h, svc: svc,
		inbox: h.accounts["home"].inbox, bus: bus, woken: woken}
}

func callCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// Flags arrive over D-Bus and are stored space-separated in the cache, so
// only IMAP atoms may pass: no spaces, quotes or other specials.
func TestServiceRejectsInvalidFlags(t *testing.T) {
	e := newServiceEnv(t)
	ctx := callCtx(t)
	for _, bad := range []string{"", "two words", `\`, "a;b", `quo"te`, `\Seen x`} {
		if err := e.client.SetFlags(ctx, e.inbox, []uint32{3, 4}, []string{bad}, nil); err == nil {
			t.Errorf("add %q accepted", bad)
		}
		if err := e.client.SetFlags(ctx, e.inbox, []uint32{3, 4}, nil, []string{bad}); err == nil {
			t.Errorf("remove %q accepted", bad)
		}
	}
	if got := e.backend.recorded(); len(got) != 0 {
		t.Errorf("invalid flags reached the backend: %v", got)
	}
	// Valid flags still go through.
	if err := e.client.SetFlags(ctx, e.inbox, []uint32{3, 4}, []string{`\Seen`}, nil); err != nil {
		t.Errorf("valid SetFlags: %v", err)
	}
	if !slices.Equal(e.backend.recorded(), []string{"flags"}) {
		t.Errorf("backend calls = %v", e.backend.recorded())
	}
}

func TestServiceMethods(t *testing.T) {
	e := newServiceEnv(t)
	ctx := callCtx(t)

	id, err := e.client.FetchBody(ctx, e.inbox, 7)
	if err != nil || id != 1007 {
		t.Errorf("FetchBody = %d, %v", id, err)
	}
	if err := e.client.SyncFolder(ctx, e.inbox); err != nil {
		t.Errorf("SyncFolder: %v", err)
	}
	if err := e.client.SetFlags(ctx, e.inbox, []uint32{3, 4}, []string{`\Seen`}, nil); err != nil {
		t.Errorf("SetFlags: %v", err)
	}
	if !slices.Equal(e.backend.recorded(), []string{"fetch", "sync", "flags"}) {
		t.Errorf("backend calls = %v", e.backend.recorded())
	}

	// Errors keep their meaning across the bus.
	if _, err := e.client.FetchBody(ctx, 9999, 1); !errors.Is(err, rpc.ErrNotFound) {
		t.Errorf("unknown folder: err = %v", err)
	}
	e.backend.setErr(errors.Join(imapsync.ErrOffline, errors.New("dial tcp: no route to host")))
	err = e.client.SyncFolder(ctx, e.inbox)
	if !errors.Is(err, rpc.ErrOffline) || !errorsContains(err, "no route to host") {
		t.Errorf("offline: err = %v", err)
	}
}

func errorsContains(err error, s string) bool {
	return err != nil && strings.Contains(err.Error(), s)
}

func TestServiceStatusAndSignals(t *testing.T) {
	e := newServiceEnv(t)
	ctx := callCtx(t)
	events, stop, err := e.client.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	waitFor := func(what string, match func(rpc.Event) bool) {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case ev := <-events:
				if match(ev) {
					return
				}
			case <-deadline:
				t.Fatalf("no %s signal", what)
			}
		}
	}

	e.hub.notify(imapsync.ConnectionChanged{Account: "home", Online: true})
	e.hub.notify(imapsync.UnreadChanged{Account: "home", Unread: 404})
	waitFor("StatusChanged", func(ev rpc.Event) bool { _, ok := ev.(rpc.StatusChanged); return ok })
	st, err := e.client.Status(ctx)
	if err != nil || len(st) != 1 || st[0] != (rpc.AccountStatus{Name: "home", Online: true, Unread: 404}) {
		t.Fatalf("Status = %+v, %v", st, err)
	}

	e.hub.notify(imapsync.NewMail{Account: "home", UID: 5, Envelope: cache.Envelope{From: cache.Address{Addr: "bob@example.com"}}})
	deadline := time.Now().Add(3 * time.Second)
	for {
		st, _ = e.client.Status(ctx)
		if st[0].New == 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st[0].New != 1 {
		t.Fatalf("new mail not in Status: %+v", st)
	}
	if err := e.client.Acknowledge(ctx); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for {
		st, _ = e.client.Status(ctx)
		if st[0].New == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st[0].New != 0 {
		t.Errorf("Acknowledge didn't clear new mail: %+v", st)
	}

	e.hub.notify(imapsync.FolderChanged{Account: "home", FolderID: e.inbox})
	waitFor("FolderChanged", func(ev rpc.Event) bool {
		fc, ok := ev.(rpc.FolderChanged)
		return ok && fc.FolderID == e.inbox
	})
}

func TestServiceNotRunningAndSecondDaemon(t *testing.T) {
	bus := dbustest.Start(t)
	c := rpc.NewClient(bus.Conn())
	if _, err := c.Status(callCtx(t)); !errors.Is(err, rpc.ErrNotRunning) {
		t.Errorf("no daemon: err = %v", err)
	}

	e := newServiceEnv(t)
	if _, err := exportService(e.bus.Conn(), nil, nil, nil, nil, nil, nil, slog.Default()); err == nil {
		t.Error("a second service claimed the bus name")
	}
}

func TestServiceDrafts(t *testing.T) {
	e := newServiceEnv(t)
	ctx := callCtx(t)
	if err := e.client.SaveDraft(ctx, "home", []byte("To: bob@example.com\r\n\r\nx")); err != nil {
		t.Fatal(err)
	}
	if err := e.client.DeleteMessages(ctx, e.inbox, []uint32{4}); err != nil {
		t.Fatal(err)
	}
	if err := e.client.MoveMessages(ctx, e.inbox, []uint32{4}, 99); err != nil {
		t.Fatal(err)
	}
	if got := e.backend.recorded(); !slices.Equal(got, []string{"draft", "delete", "move"}) {
		t.Errorf("backend calls = %v", got)
	}
	if err := e.client.SaveDraft(ctx, "nobody", []byte("x")); !errors.Is(err, rpc.ErrNotFound) {
		t.Errorf("unknown account: err = %v", err)
	}
}

func TestServiceFolders(t *testing.T) {
	e := newServiceEnv(t)
	ctx := callCtx(t)
	id, err := e.client.CreateFolder(ctx, "home", "Clients/Acme")
	if err != nil || id != 77 {
		t.Errorf("CreateFolder = %d, %v", id, err)
	}
	if err := e.client.DeleteFolder(ctx, e.inbox); err != nil {
		t.Errorf("DeleteFolder: %v", err)
	}
	want := []string{"create Clients/Acme", fmt.Sprint("delete folder ", e.inbox)}
	if !slices.Equal(e.backend.recorded(), want) {
		t.Errorf("backend calls = %v", e.backend.recorded())
	}
	if _, err := e.client.CreateFolder(ctx, "nobody", "X"); !errors.Is(err, rpc.ErrNotFound) {
		t.Errorf("unknown account: err = %v", err)
	}
}

func TestServiceSync(t *testing.T) {
	e := newServiceEnv(t)
	if err := e.client.Sync(callCtx(t)); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	select {
	case <-e.woken:
	default:
		t.Error("Sync didn't wake the sync loops")
	}
}

func TestServiceSearch(t *testing.T) {
	e := newServiceEnv(t)
	events, stop, err := e.client.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	id, err := e.client.SearchServer(callCtx(t), "home", []string{"invoice", "acme"})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	deadline := time.After(5 * time.Second)
	for done := false; !done; {
		select {
		case ev := <-events:
			switch ev := ev.(type) {
			case rpc.SearchProgress:
				got = append(got, fmt.Sprintf("%d: at %d %s %d/%d %v", ev.Search-id, ev.FolderID, ev.Folder, ev.N, ev.Of, ev.InBody))
			case rpc.SearchSkipped:
				got = append(got, fmt.Sprintf("%d: skipped %d %s %v %s", ev.Search-id, ev.FolderID, ev.Folder, ev.InBody, ev.Reason))
			case rpc.SearchFound:
				got = append(got, fmt.Sprintf("%d: %d %v %v", ev.Search-id, ev.FolderID, ev.UIDs, ev.InBody))
			case rpc.SearchDone:
				got = append(got, fmt.Sprintf("%d: done %q", ev.Search-id, ev.Err))
				done = true
			}
		case <-deadline:
			t.Fatalf("no SearchDone; got %v", got)
		}
	}
	want := []string{"0: at 5 INBOX 1/2 false", "0: 5 [1 2] false", "0: skipped 6 Archive false no answer in 30s",
		"0: 6 [9] true", `0: done ""`}
	if !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
	if !slices.Contains(e.backend.recorded(), "search invoice acme") {
		t.Errorf("backend calls = %v", e.backend.recorded())
	}
	if _, err := e.client.SearchServer(callCtx(t), "nobody", []string{"x"}); !errors.Is(err, rpc.ErrNotFound) {
		t.Errorf("SearchServer of an unknown account: %v", err)
	}

	// Shutting down waits for the searches, and none start after it.
	e.svc.close()
	if _, err := e.client.SearchServer(callCtx(t), "home", []string{"x"}); err == nil ||
		!strings.Contains(err.Error(), errShuttingDown.Error()) {
		t.Errorf("SearchServer after close: %v", err)
	}
}

// fakeFilters keeps scripts by account; "home" has filters, others don't,
// and a script containing "broken" is rejected like a server would.
type fakeFilters struct {
	mu      sync.Mutex
	scripts map[string]string
}

func (f *fakeFilters) GetFilters(_ context.Context, account string) (string, string, error) {
	if account != "home" {
		return "", "", errNoFilters
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.scripts[account], "roundcube", nil
}

func (f *fakeFilters) PutFilters(_ context.Context, account, script string) error {
	if account != "home" {
		return errNoFilters
	}
	if strings.Contains(script, "broken") {
		return fmt.Errorf("%w: line 1: error: unknown command 'broken'.\nerror: validation failed.", sieve.ErrRejected)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scripts[account] = script
	return nil
}

func TestServiceFilters(t *testing.T) {
	e := newServiceEnv(t)
	ctx := callCtx(t)
	if s, other, err := e.client.GetFilters(ctx, "home"); err != nil || s != "" || other != "roundcube" {
		t.Errorf("GetFilters = %q, %q, %v", s, other, err)
	}
	if err := e.client.PutFilters(ctx, "home", "keep;\n"); err != nil {
		t.Fatal(err)
	}
	if s, _, _ := e.client.GetFilters(ctx, "home"); s != "keep;\n" {
		t.Errorf("after PutFilters: %q", s)
	}
	err := e.client.PutFilters(ctx, "home", "broken;")
	if !errors.Is(err, rpc.ErrRejected) || !strings.Contains(err.Error(), "unknown command 'broken'. error: validation failed.") {
		t.Errorf("a broken script: %v", err)
	}
	if _, _, err := e.client.GetFilters(ctx, "gmail"); !errors.Is(err, rpc.ErrUnsupported) {
		t.Errorf("an account without filters: %v", err)
	}
}
