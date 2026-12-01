package imapsync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"

	"foonmail/internal/cache"
	"foonmail/internal/config"
)

// env is a test server, a cache, a Syncer and a "phone" client that makes
// changes on the server the way another device would.
type env struct {
	t      *testing.T
	addr   string
	db     *cache.DB
	syncer *Syncer
	phone  *imapclient.Client
	waker  *Waker

	mu     sync.Mutex
	events []Event
	cancel context.CancelFunc
	done   chan struct{}
}

func newEnv(t *testing.T, folders ...string) *env {
	t.Helper()
	return newEnvCaps(t, imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapIMAP4rev2: {}}, folders...)
}

// newEnvCaps is newEnv with a server that announces caps.
func newEnvCaps(t *testing.T, caps imap.CapSet, folders ...string) *env {
	t.Helper()
	mem := imapmemserver.New()
	user := imapmemserver.NewUser("u", "p")
	for _, f := range append([]string{"INBOX"}, folders...) {
		_ = user.Create(f, nil)
	}
	mem.AddUser(user)
	srv := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return mem.NewSession(), nil, nil
		},
		Caps:         caps,
		InsecureAuth: true,
		Logger:       log.New(io.Discard, "", 0),
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	db, err := cache.Open(filepath.Join(t.TempDir(), "mail.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	e := &env{t: t, addr: ln.Addr().String(), db: db, waker: &Waker{}}
	e.phone = e.client()
	e.syncer = e.newSyncer()
	return e
}

func (e *env) newSyncer() *Syncer {
	host, port, _ := net.SplitHostPort(e.addr)
	p, _ := strconv.Atoi(port)
	acct := &config.Account{
		Name:  "test",
		Email: "me@example.com",
		IMAP:  config.Server{Host: host, Port: p, Username: "u", Security: config.SecurityTLS},
		Folders: config.Folders{
			Watched:      []string{"Sent"},
			PollInterval: 50 * time.Millisecond,
		},
	}
	s, err := New(context.Background(), Options{
		Account:  acct,
		DB:       e.db,
		Log:      testLogger(),
		Password: func(config.Server) (string, error) { return "p", nil },
		Notify: func(ev Event) {
			e.mu.Lock()
			e.events = append(e.events, ev)
			e.mu.Unlock()
		},
		Dial: func(srv config.Server, opts *imapclient.Options) (*imapclient.Client, error) {
			return imapclient.DialInsecure(srv.Address(), opts)
		},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *env) client() *imapclient.Client {
	e.t.Helper()
	c, err := imapclient.DialInsecure(e.addr, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { c.Close() })
	if err := c.Login("u", "p").Wait(); err != nil {
		e.t.Fatal(err)
	}
	return c
}

func (e *env) start() {
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel, e.done = cancel, make(chan struct{})
	go func() {
		e.syncer.Run(ctx, e.waker.Subscribe(), e.waker.Subscribe())
		close(e.done)
	}()
}

func (e *env) stop() {
	e.cancel()
	select {
	case <-e.done:
	case <-time.After(5 * time.Second):
		e.t.Fatal("Run did not return after cancel")
	}
}

func (e *env) eventually(what string, cond func() bool) {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.t.Fatalf("timed out waiting for %s", what)
}

func (e *env) folder(name string) (cache.Folder, bool) {
	fs, err := e.db.Folders(context.Background(), e.syncer.accountID)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, f := range fs {
		if f.Name == name {
			return f, true
		}
	}
	return cache.Folder{}, false
}

func (e *env) uids(name string) []uint32 {
	f, ok := e.folder(name)
	if !ok {
		return nil
	}
	u, err := e.db.UIDs(context.Background(), f.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	return u
}

func (e *env) newMail() []NewMail {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []NewMail
	for _, ev := range e.events {
		if n, ok := ev.(NewMail); ok {
			out = append(out, n)
		}
	}
	return out
}

func (e *env) lastUnread() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i := len(e.events) - 1; i >= 0; i-- {
		if u, ok := e.events[i].(UnreadChanged); ok {
			return u.Unread
		}
	}
	return -1
}

// Phone actions.

func (e *env) appendTo(mailbox, subject string, headers ...string) {
	e.t.Helper()
	msg := fmt.Sprintf("From: Bob Example <bob@example.com>\r\nTo: me@example.com\r\nSubject: %s\r\n"+
		"Date: Wed, 04 Nov 2026 12:00:00 +0200\r\nMessage-ID: <%s@example.com>\r\n%s\r\nHello\r\n",
		subject, strings.ReplaceAll(subject, " ", "-"), strings.Join(headers, ""))
	cmd := e.phone.Append(mailbox, int64(len(msg)), nil)
	if _, err := cmd.Write([]byte(msg)); err != nil {
		e.t.Fatal(err)
	}
	if err := cmd.Close(); err != nil {
		e.t.Fatal(err)
	}
	if _, err := cmd.Wait(); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) phoneSelect(mailbox string) {
	e.t.Helper()
	if _, err := e.phone.Select(mailbox, nil).Wait(); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) markSeen(mailbox string, uid uint32) {
	e.t.Helper()
	e.phoneSelect(mailbox)
	err := e.phone.Store(imap.UIDSetNum(imap.UID(uid)),
		&imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagSeen}}, nil).Close()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) delete(mailbox string, uid uint32) {
	e.t.Helper()
	e.phoneSelect(mailbox)
	err := e.phone.Store(imap.UIDSetNum(imap.UID(uid)),
		&imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close()
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.phone.Expunge().Close(); err != nil {
		e.t.Fatal(err)
	}
}

// Tests.

func TestInitialSyncThenLiveChanges(t *testing.T) {
	e := newEnv(t, "Sent")
	e.appendTo("INBOX", "first")
	e.appendTo("INBOX", "second reply",
		"In-Reply-To: <first@example.com>\r\n",
		"References: <root@example.com>\r\n <first@example.com>\r\n")
	e.appendTo("Sent", "my answer")

	e.start()
	defer e.stop()
	e.eventually("INBOX synced", func() bool { return slices.Equal(e.uids("INBOX"), []uint32{1, 2}) })
	e.eventually("Sent synced", func() bool { return len(e.uids("Sent")) == 1 })
	e.eventually("unread count", func() bool { return e.lastUnread() == 2 })
	if n := e.newMail(); len(n) != 0 {
		t.Errorf("first sync notified about %d messages; it must not", len(n))
	}

	// Envelope and threading headers made it into the cache.
	inbox, _ := e.folder("INBOX")
	list, err := e.db.List(context.Background(), inbox.ID, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	var reply cache.Summary
	for _, s := range list {
		if s.UID == 2 {
			reply = s
		}
	}
	if reply.Subject != "second reply" || reply.From != (cache.Address{Name: "Bob Example", Addr: "bob@example.com"}) {
		t.Errorf("reply summary = %+v", reply)
	}
	h, err := e.db.Header(context.Background(), reply.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(h.References, []string{"root@example.com", "first@example.com"}) ||
		h.InReplyTo != "first@example.com" || h.MessageID != "second-reply@example.com" || h.To != "me@example.com" {
		t.Errorf("header = %+v", h)
	}

	// New mail while in IDLE.
	e.appendTo("INBOX", "third")
	e.eventually("new mail event", func() bool { return len(e.newMail()) == 1 })
	if n := e.newMail()[0]; n.Envelope.Subject != "third" || n.UID != 3 || n.Seen {
		t.Errorf("NewMail = %+v", n)
	}
	e.eventually("third in cache", func() bool { return slices.Equal(e.uids("INBOX"), []uint32{1, 2, 3}) })

	// Read on the phone.
	e.markSeen("INBOX", 1)
	e.eventually("flag change in cache", func() bool {
		flags, _ := e.db.Flags(context.Background(), inbox.ID)
		return slices.Contains(flags[1], `\Seen`)
	})
	e.eventually("unread count after read", func() bool { return e.lastUnread() == 2 })

	// Deleted on the phone.
	e.delete("INBOX", 2)
	e.eventually("expunge in cache", func() bool { return slices.Equal(e.uids("INBOX"), []uint32{1, 3}) })

	// A watched folder picks up changes by polling.
	e.appendTo("Sent", "another answer")
	e.eventually("Sent poll", func() bool { return len(e.uids("Sent")) == 2 })
	if len(e.newMail()) != 1 {
		t.Errorf("mail in Sent must not notify; got %d NewMail events", len(e.newMail()))
	}
}

func TestResyncAfterRestartNotifiesWhatArrived(t *testing.T) {
	e := newEnv(t, "Sent")
	e.appendTo("INBOX", "a")
	e.appendTo("INBOX", "b")
	e.appendTo("INBOX", "c")

	e.start()
	e.eventually("initial sync", func() bool { return len(e.uids("INBOX")) == 3 })
	e.stop()

	// While disconnected.
	e.delete("INBOX", 1)
	e.markSeen("INBOX", 3)
	e.appendTo("INBOX", "d")

	e.start() // same Syncer: this is a reconnect, not a fresh start
	defer e.stop()
	e.eventually("resync", func() bool { return slices.Equal(e.uids("INBOX"), []uint32{2, 3, 4}) })
	inbox, _ := e.folder("INBOX")
	flags, _ := e.db.Flags(context.Background(), inbox.ID)
	if !slices.Contains(flags[3], `\Seen`) {
		t.Errorf("flag change while away not applied: %v", flags)
	}
	e.eventually("NewMail for mail that arrived while away", func() bool {
		n := e.newMail()
		return len(n) == 1 && n[0].Envelope.Subject == "d"
	})
}

func TestFreshProcessDoesNotNotify(t *testing.T) {
	e := newEnv(t)
	e.appendTo("INBOX", "a")
	e.start()
	e.eventually("sync", func() bool { return len(e.uids("INBOX")) == 1 })
	e.stop()

	e.appendTo("INBOX", "b")
	e.syncer = e.newSyncer() // like restarting the daemon
	e.start()
	defer e.stop()
	e.eventually("sync after restart", func() bool { return len(e.uids("INBOX")) == 2 })
	if n := e.newMail(); len(n) != 0 {
		t.Errorf("first sync of a new process notified: %+v", n)
	}
}

func TestFolderRecreatedAndDeleted(t *testing.T) {
	e := newEnv(t, "Sent", "Old")
	e.appendTo("Sent", "x")
	e.start()
	defer e.stop()
	e.eventually("Sent synced", func() bool { return len(e.uids("Sent")) == 1 })
	before, _ := e.folder("Sent")

	// Recreating a folder gives it a new UIDVALIDITY: the old UIDs mean nothing.
	if err := e.phone.Delete("Sent").Wait(); err != nil {
		t.Fatal(err)
	}
	if err := e.phone.Create("Sent", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	e.appendTo("Sent", "y")
	e.eventually("Sent refetched under the new UIDVALIDITY", func() bool {
		f, ok := e.folder("Sent")
		return ok && f.UIDValidity != before.UIDValidity && slices.Equal(e.uids("Sent"), []uint32{1})
	})
	f, _ := e.folder("Sent")
	list, _ := e.db.List(context.Background(), f.ID, 10, 0)
	if len(list) != 1 || list[0].Subject != "y" {
		t.Errorf("Sent after recreate = %+v", list)
	}

	if err := e.phone.Delete("Old").Wait(); err != nil {
		t.Fatal(err)
	}
	e.eventually("deleted folder dropped from cache", func() bool { _, ok := e.folder("Old"); return !ok })
}

func TestResumeReconnects(t *testing.T) {
	e := newEnv(t)
	e.start()
	defer e.stop()
	connected := func() int {
		e.mu.Lock()
		defer e.mu.Unlock()
		n := 0
		for _, ev := range e.events {
			if c, ok := ev.(ConnectionChanged); ok && c.Online {
				n++
			}
		}
		return n
	}
	e.eventually("first connection", func() bool { return connected() == 1 })
	e.waker.Wake()
	e.eventually("reconnected after resume", func() bool { return connected() == 2 })
}

// Started without a network, the loops wait to retry; a wake (the network
// coming up, or a manual sync) connects at once instead of at the retry.
func TestWakeRetriesNow(t *testing.T) {
	e := newEnv(t)
	var offline atomic.Bool
	var dials atomic.Int32
	offline.Store(true)
	dial := e.syncer.opts.Dial
	e.syncer.opts.Dial = func(srv config.Server, opts *imapclient.Options) (*imapclient.Client, error) {
		dials.Add(1)
		if offline.Load() {
			return nil, errors.New("network is unreachable")
		}
		return dial(srv, opts)
	}
	e.syncer.firstBackoff = time.Hour
	e.start()
	defer e.stop()
	e.eventually("both connections failing", func() bool { return dials.Load() == 2 })
	offline.Store(false)
	e.waker.Wake()
	e.eventually("connected after the wake", func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		for _, ev := range e.events {
			if c, ok := ev.(ConnectionChanged); ok && c.Online {
				return true
			}
		}
		return false
	})
}

func TestParseReferences(t *testing.T) {
	got := parseReferences([]byte("References: <a@x>\r\n\t<b@y> junk <c@z>\r\n\r\n"))
	if !slices.Equal(got, []string{"a@x", "b@y", "c@z"}) {
		t.Errorf("got %q", got)
	}
}

func TestDiffUIDs(t *testing.T) {
	added, removed := diffUIDs([]uint32{1, 2, 4, 7}, []uint32{2, 3, 4, 8, 9})
	if !slices.Equal(added, []uint32{3, 8, 9}) || !slices.Equal(removed, []uint32{1, 7}) {
		t.Errorf("added %v, removed %v", added, removed)
	}
}

// testLogger discards logs unless SYNC_TEST_LOG is set.
func testLogger() *slog.Logger {
	if os.Getenv("SYNC_TEST_LOG") != "" {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestNotifyOnlyAboveBaseline(t *testing.T) {
	var got []uint32
	s := &Syncer{acct: &config.Account{Name: "a"}, opts: Options{Notify: func(ev Event) {
		got = append(got, ev.(NewMail).UID)
	}}}
	s.setBaseline(&imap.SelectData{UIDValidity: 7, UIDNext: 10})
	s.setBaseline(&imap.SelectData{UIDValidity: 7, UIDNext: 15}) // a reconnect keeps the first baseline
	s.notifyNew([]cache.NewMessage{{UID: 8}, {UID: 9}, {UID: 10}, {UID: 12}})
	if !slices.Equal(got, []uint32{10, 12}) {
		t.Errorf("notified %v, want [10 12]", got)
	}

	got = nil
	s.setBaseline(&imap.SelectData{UIDValidity: 8, UIDNext: 3}) // UIDVALIDITY changed: new baseline
	s.notifyNew([]cache.NewMessage{{UID: 1}, {UID: 3}})
	if !slices.Equal(got, []uint32{3}) {
		t.Errorf("after UIDVALIDITY change notified %v, want [3]", got)
	}
}

func (e *env) folderChangedFor(id int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, ev := range e.events {
		if fc, ok := ev.(FolderChanged); ok && fc.FolderID == id {
			return true
		}
	}
	return false
}

func (e *env) serverFlags(mailbox string, uid uint32) []imap.Flag {
	e.t.Helper()
	e.phoneSelect(mailbox)
	msgs, err := e.phone.Fetch(imap.UIDSetNum(imap.UID(uid)), &imap.FetchOptions{Flags: true, UID: true}).Collect()
	if err != nil || len(msgs) != 1 {
		e.t.Fatalf("fetch flags: %v %v", msgs, err)
	}
	return msgs[0].Flags
}

func reqCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestSyncFolderOnRequest(t *testing.T) {
	e := newEnv(t, "Sent", "Archive")
	e.appendTo("Archive", "old one")
	e.appendTo("Archive", "old two")
	e.start()
	defer e.stop()
	e.eventually("Archive listed", func() bool { _, ok := e.folder("Archive"); return ok })
	if n := len(e.uids("Archive")); n != 0 {
		t.Fatalf("an unwatched folder was synced on its own: %d messages", n)
	}
	archive, _ := e.folder("Archive")
	if err := e.syncer.SyncFolder(reqCtx(t), archive.ID); err != nil {
		t.Fatal(err)
	}
	if got := e.uids("Archive"); !slices.Equal(got, []uint32{1, 2}) {
		t.Errorf("Archive after SyncFolder = %v", got)
	}
	if !e.folderChangedFor(archive.ID) {
		t.Error("no FolderChanged event for the synced folder")
	}
}

func TestFetchBody(t *testing.T) {
	e := newEnv(t)
	e.appendTo("INBOX", "with a body")
	e.start()
	e.eventually("synced", func() bool { return len(e.uids("INBOX")) == 1 })
	inbox, _ := e.folder("INBOX")

	id, err := e.syncer.FetchBody(reqCtx(t), inbox.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := e.db.Raw(context.Background(), id)
	if err != nil || !strings.Contains(string(raw), "Subject: with a body") {
		t.Fatalf("raw = %q, %v", raw, err)
	}
	if slices.Contains(e.serverFlags("INBOX", 1), imap.FlagSeen) {
		t.Error("fetching the body marked the message read on the server")
	}

	// A message the cache hasn't seen yet is synced first.
	e.appendTo("INBOX", "brand new")
	id2, err := e.syncer.FetchBody(reqCtx(t), inbox.ID, 2)
	if err != nil || id2 == id {
		t.Errorf("FetchBody of a new message: %d, %v", id2, err)
	}
	if _, err := e.syncer.FetchBody(reqCtx(t), inbox.ID, 99); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown UID: err = %v", err)
	}

	// Offline, a fetched body comes from the cache.
	e.stop()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if got, err := e.syncer.FetchBody(ctx, inbox.ID, 1); err != nil || got != id {
		t.Errorf("cached FetchBody while stopped = %d, %v", got, err)
	}
	e.start()
	defer e.stop()
}

func TestSetFlags(t *testing.T) {
	e := newEnv(t)
	e.appendTo("INBOX", "a")
	e.appendTo("INBOX", "b")
	e.start()
	defer e.stop()
	e.eventually("synced", func() bool { return len(e.uids("INBOX")) == 2 })
	inbox, _ := e.folder("INBOX")

	if err := e.syncer.SetFlags(reqCtx(t), inbox.ID, []uint32{1, 2}, []string{`\Seen`, `\Flagged`}, nil); err != nil {
		t.Fatal(err)
	}
	if f := e.serverFlags("INBOX", 2); !slices.Contains(f, imap.FlagSeen) || !slices.Contains(f, imap.FlagFlagged) {
		t.Errorf("server flags = %v", f)
	}
	flags, _ := e.db.Flags(context.Background(), inbox.ID)
	if !slices.Equal(flags[1], []string{`\Flagged`, `\Seen`}) {
		t.Errorf("cache flags = %v", flags[1])
	}

	if err := e.syncer.SetFlags(reqCtx(t), inbox.ID, []uint32{1}, nil, []string{`\Seen`}); err != nil {
		t.Fatal(err)
	}
	if f := e.serverFlags("INBOX", 1); slices.Contains(f, imap.FlagSeen) {
		t.Errorf("\\Seen not removed on the server: %v", f)
	}
	e.eventually("unread count after marking unread", func() bool { return e.lastUnread() == 1 })

	if err := e.syncer.SetFlags(reqCtx(t), 9999, []uint32{1}, []string{`\Seen`}, nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown folder: err = %v", err)
	}
}

func TestRequestsWhileOffline(t *testing.T) {
	e := newEnv(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	e.addr = ln.Addr().String()
	ln.Close() // nothing listens here any more
	e.syncer = e.newSyncer()
	e.start()
	defer e.stop()

	start := time.Now()
	err = e.syncer.SyncFolder(reqCtx(t), 1)
	if !errors.Is(err, ErrOffline) {
		t.Errorf("err = %v, want ErrOffline", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("offline answer took %s", time.Since(start))
	}
}

func TestAppendSentAndDraft(t *testing.T) {
	e := newEnv(t, "Sent")
	// Only the first folder refresh, so the hand-set \Sent stays.
	e.syncer.acct.Folders.PollInterval = time.Hour
	e.start()
	defer e.stop()
	sent := e.markSpecial("Sent", `\Sent`)

	raw := []byte("From: me@example.com\r\nTo: bob@example.com\r\nSubject: Sent copy\r\nMessage-ID: <copy@x>\r\n\r\nHi\r\n")
	if err := e.syncer.AppendSent(reqCtx(t), raw); err != nil {
		t.Fatal(err)
	}
	if got := e.uids("Sent"); len(got) != 1 {
		t.Fatalf("Sent in the cache after append = %v", got)
	}
	if f := e.serverFlags("Sent", e.uids("Sent")[0]); !slices.Contains(f, imap.FlagSeen) {
		t.Errorf("the Sent copy isn't marked read: %v", f)
	}
	if !e.folderChangedFor(sent.ID) {
		t.Error("no FolderChanged for Sent")
	}

	if err := e.syncer.AppendDraft(reqCtx(t), raw); !errors.Is(err, ErrNotFound) {
		t.Errorf("no Drafts folder: err = %v", err)
	}
}

func TestDeleteMessages(t *testing.T) {
	e := newEnv(t, "Drafts")
	e.appendTo("Drafts", "draft one")
	e.appendTo("Drafts", "draft two")
	e.start()
	defer e.stop()
	e.eventually("Drafts listed", func() bool { _, ok := e.folder("Drafts"); return ok })
	drafts, _ := e.folder("Drafts")
	if err := e.syncer.SyncFolder(reqCtx(t), drafts.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.syncer.DeleteMessages(reqCtx(t), drafts.ID, []uint32{1}); err != nil {
		t.Fatal(err)
	}
	if got := e.uids("Drafts"); !slices.Equal(got, []uint32{2}) {
		t.Errorf("cache after delete = %v", got)
	}
	e.phoneSelect("Drafts")
	msgs, err := e.phone.Fetch(imap.SeqSetNum(1, 2), &imap.FetchOptions{UID: true}).Collect()
	if err != nil || len(msgs) != 1 || msgs[0].UID != 2 {
		t.Errorf("server after delete: %+v, %v", msgs, err)
	}
	if !e.folderChangedFor(drafts.ID) {
		t.Error("no FolderChanged after delete")
	}
}

func TestMoveMessagesKeepsTheCachedBody(t *testing.T) {
	e := newEnv(t, "Archive")
	e.appendTo("INBOX", "keep me")
	e.appendTo("INBOX", "stay")
	e.start()
	defer e.stop()
	e.eventually("INBOX synced", func() bool { return len(e.uids("INBOX")) == 2 })
	e.eventually("Archive listed", func() bool { _, ok := e.folder("Archive"); return ok })
	inbox, _ := e.folder("INBOX")
	archive, _ := e.folder("Archive")
	if _, err := e.syncer.FetchBody(reqCtx(t), inbox.ID, 1); err != nil {
		t.Fatal(err)
	}

	if err := e.syncer.MoveMessages(reqCtx(t), inbox.ID, []uint32{1}, archive.ID); err != nil {
		t.Fatal(err)
	}
	e.eventually("INBOX without it", func() bool { return slices.Equal(e.uids("INBOX"), []uint32{2}) })
	if got := e.uids("Archive"); len(got) != 1 {
		t.Fatalf("Archive in the cache = %v", got)
	}
	list, _ := e.db.List(context.Background(), archive.ID, 10, 0)
	if len(list) != 1 || list[0].Subject != "keep me" || !list[0].Fetched {
		t.Errorf("moved message = %+v (want the body still cached)", list)
	}
	e.phoneSelect("INBOX")
	msgs, _ := e.phone.Fetch(imap.SeqSetNum(1, 2), &imap.FetchOptions{UID: true}).Collect()
	if len(msgs) != 1 || msgs[0].UID != 2 {
		t.Errorf("server INBOX after the move: %+v", msgs)
	}
	if !e.folderChangedFor(inbox.ID) || !e.folderChangedFor(archive.ID) {
		t.Error("FolderChanged missing for source or destination")
	}
	if err := e.syncer.MoveMessages(reqCtx(t), inbox.ID, []uint32{2}, 9999); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown destination: err = %v", err)
	}
}

func TestCreateAndDeleteFolder(t *testing.T) {
	e := newEnv(t, "Sent")
	e.start()
	defer e.stop()
	e.eventually("Sent listed", func() bool { _, ok := e.folder("Sent"); return ok })

	id, err := e.syncer.CreateFolder(reqCtx(t), "Clients/Acme")
	if err != nil {
		t.Fatal(err)
	}
	f, ok := e.folder("Clients/Acme") // the test server's separator is "/"
	if !ok || f.ID != id || !e.folderChangedFor(id) {
		t.Fatalf("created folder: %+v %v, id %d", f, ok, id)
	}
	boxes, _ := e.phone.List("", "*", nil).Collect()
	found := false
	for _, b := range boxes {
		found = found || b.Mailbox == "Clients/Acme"
	}
	if !found {
		t.Errorf("not on the server: %+v", boxes)
	}
	for _, bad := range []string{"Clients/Acme", "inbox", "a//b", " "} {
		if _, err := e.syncer.CreateFolder(reqCtx(t), bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("CreateFolder(%q): err = %v", bad, err)
		}
	}

	if err := e.syncer.DeleteFolder(reqCtx(t), id); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.folder("Clients/Acme"); ok {
		t.Error("deleted folder still cached")
	}
	inbox, _ := e.folder("INBOX")
	if err := e.syncer.DeleteFolder(reqCtx(t), inbox.ID); !errors.Is(err, ErrInvalid) {
		t.Errorf("deleting INBOX: err = %v", err)
	}
}

func TestServerName(t *testing.T) {
	dot := []cache.Folder{{Name: "INBOX", Delimiter: "."}, {Name: "Archives", Delimiter: "."}}
	for in, want := range map[string]string{"Clients/Acme": "Clients.Acme", " Receipts ": "Receipts", "INBOX/Github": "INBOX.Github"} {
		if got, err := serverName(in, dot); got != want || err != nil {
			t.Errorf("serverName(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := serverName("archives", dot); !errors.Is(err, ErrInvalid) {
		t.Errorf("existing name: err = %v", err)
	}
}

// markSpecial flags a folder in the cache as SPECIAL-USE would, since the
// test server has none. The folder refresh writes each folder's delimiter
// and special-use flag right after listing it, so wait for the delimiter
// first, or that write clears the flag again. Every later refresh clears it
// too: use a poll interval longer than the test.
func (e *env) markSpecial(name, attr string) cache.Folder {
	e.t.Helper()
	e.eventually(name+" listed", func() bool { f, ok := e.folder(name); return ok && f.Delimiter != "" })
	f, _ := e.folder(name)
	if err := e.db.SetFolderInfo(context.Background(), f.ID, f.Delimiter, attr); err != nil {
		e.t.Fatal(err)
	}
	return f
}

func (e *env) appendRaw(mailbox, msg string) {
	e.t.Helper()
	cmd := e.phone.Append(mailbox, int64(len(msg)), nil)
	if _, err := cmd.Write([]byte(msg)); err != nil {
		e.t.Fatal(err)
	}
	if err := cmd.Close(); err != nil {
		e.t.Fatal(err)
	}
	if _, err := cmd.Wait(); err != nil {
		e.t.Fatal(err)
	}
}

func TestSearch(t *testing.T) {
	e := newEnv(t, "Sent", "Archive", "Trash")
	e.appendTo("INBOX", "Invoice for March")
	e.appendTo("Archive", "lunch")
	e.appendTo("Archive", "Invoice for April")
	e.appendRaw("Archive", "From: Kim <kim@example.org>\r\nSubject: paperwork\r\nMessage-ID: <body@example.org>\r\n"+
		"Date: Wed, 04 Nov 2026 12:00:00 +0200\r\n\r\nThe invoice is attached.\r\n")
	e.appendTo("Trash", "Invoice for May")
	// Only the first folder refresh, so the hand-set \Trash stays.
	e.syncer.acct.Folders.PollInterval = time.Hour
	e.start()
	defer e.stop()
	e.markSpecial("Trash", `\Trash`)
	e.eventually("INBOX synced", func() bool { return len(e.uids("INBOX")) == 1 })

	var found []Found
	var progress []string
	err := e.syncer.Search(reqCtx(t), []string{"invoice"}, func(ev SearchEvent) {
		switch ev := ev.(type) {
		case Found:
			found = append(found, ev)
		case Progress:
			progress = append(progress, fmt.Sprintf("%s %d/%d %v", ev.Folder, ev.N, ev.Of, ev.Body))
		case Skipped:
			t.Errorf("skipped %v", ev)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	wantProgress := []string{"INBOX 1/3 false", "Sent 2/3 false", "Archive 3/3 false",
		"INBOX 1/3 true", "Sent 2/3 true", "Archive 3/3 true"}
	if !slices.Equal(progress, wantProgress) {
		t.Errorf("progress %q, want %q", progress, wantProgress)
	}
	inbox, _ := e.folder("INBOX")
	archive, _ := e.folder("Archive")
	want := []Found{
		{FolderID: inbox.ID, UIDs: []uint32{1}},
		{FolderID: archive.ID, UIDs: []uint32{2}},
		{FolderID: archive.ID, UIDs: []uint32{3}, InBody: true},
	}
	if fmt.Sprint(found) != fmt.Sprint(want) {
		t.Errorf("found %v, want %v (INBOX first, headers before bodies, no Trash)", found, want)
	}
	// Archive was never synced: it now holds just the results.
	if got := e.uids("Archive"); !slices.Equal(got, []uint32{2, 3}) {
		t.Errorf("Archive in the cache = %v, want the two results", got)
	}
	if f, _ := e.folder("Archive"); f.UIDValidity == 0 || f.HighestModSeq != 0 {
		t.Errorf("Archive sync state = %d/%d: want its UIDVALIDITY and no modseq", f.UIDValidity, f.HighestModSeq)
	}
	// A later sync fills in the rest.
	if err := e.syncer.SyncFolder(reqCtx(t), archive.ID); err != nil {
		t.Fatal(err)
	}
	if got := e.uids("Archive"); !slices.Equal(got, []uint32{1, 2, 3}) {
		t.Errorf("Archive after a sync = %v", got)
	}
}

func TestSearchCancel(t *testing.T) {
	e := newEnv(t)
	e.appendTo("INBOX", "Invoice")
	e.start()
	defer e.stop()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := e.syncer.Search(ctx, []string{"invoice"}, func(ev SearchEvent) {
		if _, ok := ev.(Found); ok {
			t.Error("found after cancel")
		}
	}); err == nil {
		t.Error("a cancelled search returned no error")
	}
}

// stallConn swallows the UID SEARCH sent after selecting one mailbox, so
// the server never answers it, as when Dovecot waits for its indexer. It
// passes commands on a line at a time, as the client may write one in
// pieces.
type stallConn struct {
	net.Conn
	mailbox  string
	selected bool
	line     []byte
}

func (c *stallConn) Write(p []byte) (int, error) {
	c.line = append(c.line, p...)
	for {
		i := bytes.Index(c.line, []byte("\r\n"))
		if i < 0 {
			return len(p), nil
		}
		line := c.line[:i+2]
		c.line = c.line[i+2:]
		switch {
		case bytes.Contains(line, []byte("EXAMINE ")):
			c.selected = bytes.Contains(line, []byte(c.mailbox))
		case c.selected && bytes.Contains(line, []byte("UID SEARCH")):
			continue
		}
		if _, err := c.Conn.Write(line); err != nil {
			return 0, err
		}
	}
}

func TestSearchSkipsAFolderThatDoesNotAnswer(t *testing.T) {
	e := newEnv(t, "Sent", "Archive")
	e.appendTo("INBOX", "Invoice for March")
	e.appendTo("Archive", "Invoice for April")
	e.appendTo("Sent", "Invoice sent")
	e.start()
	defer e.stop()
	e.eventually("folders listed", func() bool {
		_, archive := e.folder("Archive")
		_, sent := e.folder("Sent")
		return archive && sent
	})
	// Search has a connection of its own. Stop syncing, or a folder poll
	// can drop Vanished from the cache before the search lists it.
	e.stop()
	// Gone on the server but still in the cache: SELECT fails.
	if _, err := e.db.EnsureFolder(context.Background(), e.syncer.AccountID(), "Vanished"); err != nil {
		t.Fatal(err)
	}
	e.syncer.opts.Dial = func(srv config.Server, opts *imapclient.Options) (*imapclient.Client, error) {
		conn, err := net.Dial("tcp", srv.Address())
		if err != nil {
			return nil, err
		}
		return imapclient.New(&stallConn{Conn: conn, mailbox: "Sent"}, opts), nil
	}
	oldHeader, oldBody := headerSearchTimeout, bodySearchTimeout
	headerSearchTimeout, bodySearchTimeout = 300*time.Millisecond, 300*time.Millisecond
	defer func() { headerSearchTimeout, bodySearchTimeout = oldHeader, oldBody }()

	var got []string
	err := e.syncer.Search(reqCtx(t), []string{"invoice"}, func(ev SearchEvent) {
		switch ev := ev.(type) {
		case Found:
			f, _ := e.db.FolderByID(context.Background(), ev.FolderID)
			got = append(got, fmt.Sprintf("found %s %v %v", f.Name, ev.UIDs, ev.InBody))
		case Skipped:
			got = append(got, fmt.Sprintf("skipped %s %v: %s", ev.Folder, ev.Body, ev.Reason))
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	// Sent never answers: it is skipped in both passes, and the search
	// goes on with the next folder on a new connection. Vanished fails.
	// (The test server has no SPECIAL-USE, so Sent sorts by name.)
	want := []string{
		"found INBOX [1] false",
		"skipped Vanished false: select Vanished",
		"skipped Sent false: no answer in 300ms",
		"found Archive [1] false",
		"skipped Vanished true: select Vanished",
		"skipped Sent true: no answer in 300ms",
	}
	if len(got) != len(want) {
		t.Fatalf("events %q", got)
	}
	for i, w := range want {
		if !strings.HasPrefix(got[i], w) {
			t.Errorf("event %d = %q, want %q…", i, got[i], w)
		}
	}
}

// fetched reports whether the cache has the body of a message.
func (e *env) fetched(folder string, uid uint32) bool {
	f, ok := e.folder(folder)
	if !ok {
		return false
	}
	sts, err := e.db.BodyStates(context.Background(), f.ID, []uint32{uid})
	return err == nil && len(sts) == 1 && sts[0].Fetched
}

func TestFetchBodies(t *testing.T) {
	e := newEnv(t, "Archive")
	for _, s := range []string{"one", "two", "three"} {
		e.appendTo("Archive", s)
	}
	e.start()
	defer e.stop()
	e.eventually("folders listed", func() bool { _, ok := e.folder("Archive"); return ok })
	archive, _ := e.folder("Archive")

	// Archive isn't watched: the first fetch syncs it, then gets all three.
	if err := e.syncer.FetchBodies(reqCtx(t), archive.ID, []uint32{1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	for uid := uint32(1); uid <= 3; uid++ {
		if !e.fetched("Archive", uid) {
			t.Errorf("uid %d not fetched", uid)
		}
		if slices.Contains(e.serverFlags("Archive", uid), imap.FlagSeen) {
			t.Errorf("fetching uid %d marked it read on the server", uid)
		}
	}

	// A UID that isn't there fails, after the others are stored.
	e.appendTo("Archive", "four")
	err := e.syncer.FetchBodies(reqCtx(t), archive.ID, []uint32{4, 99})
	if !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "99") {
		t.Errorf("unknown UID: err = %v", err)
	}
	if !e.fetched("Archive", 4) {
		t.Error("uid 4 not fetched alongside the unknown one")
	}
}

func TestPrefetch(t *testing.T) {
	e := newEnv(t)
	// uid 1 is older than the newest prefetchCount; the newest is big.
	e.appendTo("INBOX", "old")
	for i := range prefetchCount - 1 {
		e.appendTo("INBOX", fmt.Sprintf("recent %d", i))
	}
	big := uint32(prefetchCount + 1)
	e.appendRaw("INBOX", "Subject: big\r\nDate: Wed, 04 Nov 2026 12:00:00 +0200\r\n\r\n"+
		strings.Repeat("x", prefetchMaxSize)+"\r\n")
	e.start()
	defer e.stop()

	// The newest messages are fetched without anyone asking.
	last := big - 1
	e.eventually("newest prefetched", func() bool {
		for uid := uint32(2); uid <= last; uid++ {
			if !e.fetched("INBOX", uid) {
				return false
			}
		}
		return true
	})
	if slices.Contains(e.serverFlags("INBOX", last), imap.FlagSeen) {
		t.Error("prefetching marked a message read on the server")
	}

	// New mail is prefetched as it arrives.
	e.appendTo("INBOX", "newer")
	e.eventually("new mail prefetched", func() bool { return e.fetched("INBOX", big+1) })

	// Older messages and big ones are left for when they're opened.
	time.Sleep(200 * time.Millisecond) // a few polls, each of which prefetches
	if e.fetched("INBOX", 1) {
		t.Error("a message older than the newest prefetchCount was prefetched")
	}
	if e.fetched("INBOX", big) {
		t.Error("a message over prefetchMaxSize was prefetched")
	}
}

// freezableConn stops talking once frozen, like a link that died without
// either side noticing: writes go nowhere and what the server sends is
// dropped, so commands wait for an answer that never comes.
type freezableConn struct {
	net.Conn
	frozen *atomic.Bool
}

func (c freezableConn) Read(p []byte) (int, error) {
	for {
		n, err := c.Conn.Read(p)
		if err != nil || !c.frozen.Load() {
			return n, err
		}
	}
}

func (c freezableConn) Write(p []byte) (int, error) {
	if c.frozen.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func TestShutdownDoesNotWaitOnADeadServer(t *testing.T) {
	e := newEnv(t, "Sent")
	var frozen atomic.Bool
	e.syncer.opts.Dial = func(srv config.Server, opts *imapclient.Options) (*imapclient.Client, error) {
		conn, err := net.Dial("tcp", srv.Address())
		if err != nil {
			return nil, err
		}
		return imapclient.New(freezableConn{conn, &frozen}, opts), nil
	}
	e.appendTo("INBOX", "hello")
	e.start()
	e.eventually("online", func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return slices.ContainsFunc(e.events, func(ev Event) bool { c, ok := ev.(ConnectionChanged); return ok && c.Online })
	})
	e.eventually("folders listed", func() bool { _, ok := e.folder("Sent"); return ok })

	// Ending IDLE and logging out would each wait commandTimeout, and the
	// LOGOUT after a failed DONE would never be answered at all.
	frozen.Store(true)
	start := time.Now()
	e.cancel()
	select {
	case <-e.done:
	case <-time.After(shutdownGrace + 3*time.Second):
		t.Fatalf("Run still running %s after cancel", time.Since(start).Round(time.Millisecond))
	}
}

// serverUIDs lists a mailbox's UIDs and flags on the server.
func (e *env) serverUIDs(mailbox string) map[uint32][]imap.Flag {
	e.t.Helper()
	e.phoneSelect(mailbox)
	msgs, err := e.phone.Fetch(imap.SeqSet{{Start: 1, Stop: 0}}, &imap.FetchOptions{UID: true, Flags: true}).Collect()
	if err != nil && !strings.Contains(err.Error(), "No messages") {
		e.t.Fatal(err)
	}
	out := map[uint32][]imap.Flag{}
	for _, m := range msgs {
		out[uint32(m.UID)] = m.Flags
	}
	return out
}

// Without MOVE, a move is COPY, then STORE \Deleted and UID EXPUNGE of just
// the moved messages, and only once the COPY worked: go-imap's own fallback
// pipelines all three and expunges with a plain EXPUNGE.
func TestMoveWithoutMoveCapability(t *testing.T) {
	for _, uidplus := range []bool{true, false} {
		t.Run(fmt.Sprintf("uidplus=%v", uidplus), func(t *testing.T) {
			caps := imap.CapSet{imap.CapIMAP4rev1: {}}
			if uidplus {
				caps[imap.CapUIDPlus] = struct{}{}
			}
			e := newEnvCaps(t, caps, "Archive", "Gone")
			e.appendTo("INBOX", "marked elsewhere")
			e.appendTo("INBOX", "move me")
			e.appendTo("INBOX", "stay")
			// Another client marked 1 \Deleted without expunging it.
			e.phoneSelect("INBOX")
			if err := e.phone.Store(imap.UIDSetNum(1), &imap.StoreFlags{Op: imap.StoreFlagsAdd,
				Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close(); err != nil {
				t.Fatal(err)
			}
			e.start()
			defer e.stop()
			e.eventually("INBOX synced", func() bool { return len(e.uids("INBOX")) == 3 })
			e.eventually("folders listed", func() bool { _, ok := e.folder("Gone"); return ok })
			inbox, _ := e.folder("INBOX")
			archive, _ := e.folder("Archive")
			gone, _ := e.folder("Gone")

			// A COPY that fails leaves the source alone.
			if err := e.phone.Delete("Gone").Wait(); err != nil {
				t.Fatal(err)
			}
			if err := e.syncer.MoveMessages(reqCtx(t), inbox.ID, []uint32{2}, gone.ID); err == nil {
				t.Error("move to a folder gone from the server: no error")
			}
			if got := e.serverUIDs("INBOX"); len(got) != 3 || slices.Contains(got[2], imap.FlagDeleted) {
				t.Fatalf("server INBOX after a failed move: %v", got)
			}

			if err := e.syncer.MoveMessages(reqCtx(t), inbox.ID, []uint32{2}, archive.ID); err != nil {
				t.Fatal(err)
			}
			if got := e.serverUIDs("Archive"); len(got) != 1 {
				t.Errorf("server Archive after the move: %v", got)
			}
			got := e.serverUIDs("INBOX")
			if _, ok := got[1]; !ok {
				t.Errorf("message 1, marked \\Deleted elsewhere, was expunged: %v", got)
			}
			if _, ok := got[3]; !ok {
				t.Errorf("message 3 is gone: %v", got)
			}
			if uidplus {
				if _, ok := got[2]; ok {
					t.Errorf("moved message still in INBOX: %v", got)
				}
				e.eventually("INBOX without it", func() bool { return !slices.Contains(e.uids("INBOX"), 2) })
			} else if !slices.Contains(got[2], imap.FlagDeleted) {
				t.Errorf("without UIDPLUS the moved message should be left marked \\Deleted: %v", got)
			}
		})
	}
}

// hookConn calls before once, just before the client first sends a line
// containing match.
type hookConn struct {
	net.Conn
	match  string
	before func()
	once   *sync.Once
}

func (c hookConn) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(c.match)) {
		c.once.Do(c.before)
	}
	return c.Conn.Write(p)
}

// An EXPUNGE that arrives while the first INBOX sync fetches new messages
// can't be applied yet. Dropping it left a stale UID in the live state, and
// every later EXPUNGE then removed the wrong message from the cache.
func TestExpungeDuringFirstSync(t *testing.T) {
	e := newEnv(t)
	for i := 1; i <= 5; i++ {
		e.appendTo("INBOX", fmt.Sprintf("message %d", i))
	}
	var once sync.Once
	e.syncer.opts.Dial = func(srv config.Server, opts *imapclient.Options) (*imapclient.Client, error) {
		conn, err := net.Dial("tcp", srv.Address())
		if err != nil {
			return nil, err
		}
		if opts.UnilateralDataHandler != nil { // the INBOX connection
			conn = hookConn{conn, "UID FETCH", func() { e.delete("INBOX", 2) }, &once}
		}
		return imapclient.New(conn, opts), nil
	}
	e.start()
	defer e.stop()
	e.eventually("INBOX synced", func() bool { return slices.Equal(e.uids("INBOX"), []uint32{1, 3, 4, 5}) })
	e.eventually("online", func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return slices.ContainsFunc(e.events, func(ev Event) bool { c, ok := ev.(ConnectionChanged); return ok && c.Online })
	})

	e.delete("INBOX", 4)
	e.eventually("the right message expunged", func() bool { return slices.Equal(e.uids("INBOX"), []uint32{1, 3, 5}) })
}

// go-imap delivers an unsolicited FETCH on a goroutine of its own and EXPUNGE
// in order, so "* 3 FETCH (FLAGS (\Deleted \Seen))" then "* 3 EXPUNGE" can
// reach applyEvents the other way round. The FETCH's sequence number must
// not then be mapped onto the message after the expunged one.
func TestFlagFetchAfterExpungeHitsNoNeighbour(t *testing.T) {
	e := newEnv(t)
	for i := 1; i <= 5; i++ {
		e.appendTo("INBOX", fmt.Sprintf("message %d", i))
	}
	ctx := context.Background()
	c := e.client()
	sel, err := c.Select("INBOX", nil).Wait()
	if err != nil {
		t.Fatal(err)
	}
	folder, err := e.db.EnsureFolder(ctx, e.syncer.accountID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.syncer.syncSelected(ctx, c, folder, sel, false)
	if err != nil {
		t.Fatal(err)
	}
	l := &live{folder: folder, uids: res.uids}
	l.folder.UIDValidity = sel.UIDValidity

	e.delete("INBOX", 3)
	if err := c.Noop().Wait(); err != nil { // hear of it
		t.Fatal(err)
	}
	batch := []serverEvent{
		{kind: evExpunge, n: 3},
		{kind: evFetch, fetch: &imapclient.FetchMessageBuffer{SeqNum: 3,
			Flags: []imap.Flag{imap.FlagDeleted, imap.FlagSeen}}},
	}
	if err := e.syncer.applyEvents(ctx, c, l, batch, false); err != nil {
		t.Fatal(err)
	}
	if got := e.uids("INBOX"); !slices.Equal(got, []uint32{1, 2, 4, 5}) {
		t.Errorf("INBOX = %v", got)
	}
	flags, _ := e.db.Flags(ctx, folder.ID)
	if len(flags[4]) != 0 {
		t.Errorf("message 4 got the expunged message's flags: %v", flags[4])
	}
}

// silentServer accepts connections and never says anything, like a captive
// portal or a broken middlebox.
func silentServer(t *testing.T) config.Server {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var conns []net.Conn
	var mu sync.Mutex
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			c.Close()
		}
	})
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	p, _ := strconv.Atoi(port)
	return config.Server{Host: host, Port: p, Username: "u", Security: config.SecurityTLS}
}

func TestConnectToASilentServer(t *testing.T) {
	for _, sec := range []config.Security{config.SecurityTLS, config.SecurityStartTLS} {
		t.Run(string(sec), func(t *testing.T) {
			e := newEnv(t)
			e.syncer.opts.Dial = nil
			e.syncer.acct.IMAP = silentServer(t)
			e.syncer.acct.IMAP.Security = sec

			// Gives up after dialTimeout.
			defer func(d time.Duration) { dialTimeout = d }(dialTimeout)
			dialTimeout = 200 * time.Millisecond
			start := time.Now()
			if _, err := e.syncer.connect(context.Background(), nil, nil); err == nil {
				t.Fatal("connected to a server that says nothing")
			}
			if d := time.Since(start); d > 3*time.Second {
				t.Errorf("gave up after %s", d)
			}

			// And at once when woken.
			dialTimeout = time.Minute
			wake := make(chan struct{}, 1)
			done := make(chan error, 1)
			go func() {
				_, err := e.syncer.connect(context.Background(), wake, nil)
				done <- err
			}()
			time.Sleep(50 * time.Millisecond)
			wake <- struct{}{}
			select {
			case err := <-done:
				if !errors.Is(err, errWoken) {
					t.Errorf("err = %v, want errWoken", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("connect ignored the wake")
			}
		})
	}
}
