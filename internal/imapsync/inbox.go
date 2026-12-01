package imapsync

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"foonmail/internal/cache"
)

type eventKind int

const (
	evExists eventKind = iota
	evExpunge
	evFetch
)

// serverEvent is unsolicited data, passed from go-imap's reader goroutine
// to the session loop. Handlers must not send commands themselves.
type serverEvent struct {
	kind  eventKind
	n     uint32
	fetch *imapclient.FetchMessageBuffer
}

// live is the INBOX state the IDLE loop needs: UIDs by sequence number, to
// map EXPUNGE and unsolicited FETCH to UIDs.
type live struct {
	folder cache.Folder
	uids   []uint32
	modseq uint64
}

func (l *live) lastUID() uint32 {
	if len(l.uids) == 0 {
		return 0
	}
	return l.uids[len(l.uids)-1]
}

func (s *Syncer) inboxSession(ctx context.Context, wake <-chan struct{}) error {
	events := make(chan serverEvent, 1024)
	overflow := make(chan struct{}, 1)
	// Until the first sync is done there is no live state to apply events
	// to, so they are dropped, and missed notes that some were.
	var liveReady, missed atomic.Bool
	push := func(ev serverEvent) {
		if !liveReady.Load() {
			missed.Store(true)
			return
		}
		select {
		case events <- ev:
		default:
			select {
			case overflow <- struct{}{}:
			default:
			}
		}
	}
	c, err := s.connect(ctx, wake, &imapclient.UnilateralDataHandler{
		Expunge: func(seq uint32) { push(serverEvent{kind: evExpunge, n: seq}) },
		Mailbox: func(d *imapclient.UnilateralDataMailbox) {
			if d.NumMessages != nil {
				push(serverEvent{kind: evExists, n: *d.NumMessages})
			}
		},
		Fetch: func(m *imapclient.FetchMessageData) {
			if buf, err := m.Collect(); err == nil {
				push(serverEvent{kind: evFetch, fetch: buf})
			}
		},
	})
	if err != nil {
		return err
	}
	defer c.Close()
	defer closeOnCancel(ctx, c)()

	condstore := c.Caps().Has(imap.CapCondStore)
	folder, err := s.db.EnsureFolder(ctx, s.accountID, "INBOX")
	if err != nil {
		return err
	}
	sel, err := selectFolder(c, "INBOX", false, condstore)
	if err != nil {
		return err
	}
	s.setBaseline(sel)
	start := time.Now()
	res, err := s.syncInbox(ctx, c, folder, sel, condstore, &liveReady, &missed, events)
	if err != nil {
		return err
	}
	s.log.Info("INBOX synced", "messages", len(res.uids), "new", len(res.added), "gone", len(res.removed),
		"flag_changes", res.flagChanges, "ms", since(start), "method", res.method)
	s.notifyNew(res.added)
	s.notifyFolder(folder.ID, res)
	if len(res.added) > 0 {
		s.kickPrefetch()
	}
	s.notify(ConnectionChanged{Account: s.acct.Name, Online: true})
	s.notifyUnread(ctx, folder.ID)

	l := &live{folder: folder, uids: res.uids, modseq: sel.HighestModSeq}
	l.folder.UIDValidity = sel.UIDValidity
	return s.idleLoop(ctx, c, wake, events, overflow, l, condstore)
}

// maxInboxSyncs bounds how often syncInbox starts over before giving up and
// reconnecting.
const maxInboxSyncs = 3

// syncInbox syncs the selected INBOX and turns on live events. The server
// may send EXISTS, EXPUNGE or FETCH while the sync runs, such as EXPUNGE
// during the UID FETCH of new messages. Those are dropped, since there are no
// sequence numbers yet to apply them to, and the UID list the sync got may
// then be off: one stale UID shifts every later EXPUNGE onto the wrong
// message. So if any were missed, it syncs again; this time the full UID
// FETCH already reflects them (a server can't send EXPUNGE during FETCH),
// and what comes after it is buffered and applied on top.
func (s *Syncer) syncInbox(ctx context.Context, c *imapclient.Client, folder cache.Folder, sel *imap.SelectData,
	condstore bool, liveReady, missed *atomic.Bool, events chan serverEvent) (syncResult, error) {
	for i := 0; ; i++ {
		res, err := s.syncSelected(ctx, c, folder, sel, condstore)
		if err != nil {
			return res, err
		}
		liveReady.Store(true)
		if !missed.Swap(false) {
			return res, nil
		}
		if i+1 == maxInboxSyncs {
			return res, errors.New("INBOX kept changing during the first sync")
		}
		s.log.Info("INBOX changed during the first sync, syncing again")
		liveReady.Store(false)
		for len(events) > 0 {
			<-events
		}
		// Also notify what this pass added; the next one won't see it as new.
		s.notifyNew(res.added)
		s.notifyFolder(folder.ID, res)
		if folder, err = s.db.FolderByID(ctx, folder.ID); err != nil {
			return res, err
		}
	}
}

func (s *Syncer) idleLoop(ctx context.Context, c *imapclient.Client, wake <-chan struct{},
	events chan serverEvent, overflow <-chan struct{}, l *live, condstore bool) error {
	check := time.NewTicker(s.opts.CheckInterval)
	defer check.Stop()
	for {
		select {
		case <-overflow:
			return errors.New("unilateral event buffer overflow")
		default:
		}
		var idle *imapclient.IdleCommand
		if err := do(c, "idle", func() (err error) {
			idle, err = c.Idle()
			return err
		}); err != nil {
			return err
		}
		stopIdle := func() error {
			return do(c, "stop idle", func() error {
				if err := idle.Close(); err != nil {
					return err
				}
				return idle.Wait()
			})
		}

		var batch []serverEvent
	wait:
		for {
			select {
			case <-overflow:
				_ = stopIdle()
				return errors.New("unilateral event buffer overflow")
			case ev := <-events:
				batch = append(batch, ev)
				break wait
			case <-check.C:
				break wait
			case <-wake:
				return errWoken
			case <-c.Closed():
				return errors.New("connection closed by server")
			case <-ctx.Done():
				_ = stopIdle()
				_ = do(c, "logout", func() error { return c.Logout().Wait() })
				return ctx.Err()
			}
		}

		if err := stopIdle(); err != nil {
			return err
		}
		// Out of IDLE, send NOOP until it brings nothing new. A server holds
		// back updates that happen between commands, and RFC 3501 forbids
		// EXPUNGE during FETCH, so expunges made while fetchNew ran would
		// otherwise wait until some later command. NOOP also serves as the
		// periodic liveness check.
		for {
			if err := do(c, "noop", func() error { return c.Noop().Wait() }); err != nil {
				return err
			}
			select {
			case <-overflow:
				return errors.New("unilateral event buffer overflow")
			default:
			}
			for len(events) > 0 {
				batch = append(batch, <-events)
			}
			if len(batch) == 0 {
				break
			}
			if err := s.applyEvents(ctx, c, l, batch, condstore); err != nil {
				return err
			}
			batch = nil
		}
	}
}

// applyEvents writes a batch of unsolicited updates to the cache.
func (s *Syncer) applyEvents(ctx context.Context, c *imapclient.Client, l *live, batch []serverEvent, condstore bool) error {
	var flagUpdates []cache.FlagUpdate
	var removed []uint32
	exists := -1
	refresh, refreshSince := false, uint64(0)
	flush := func() error {
		if err := s.db.SetFlags(ctx, l.folder.ID, flagUpdates); err != nil {
			return err
		}
		flagUpdates = nil
		return nil
	}

	for _, ev := range batch {
		switch ev.kind {
		case evExists:
			exists = int(ev.n)
			s.log.Debug("server: EXISTS", "count", ev.n, "known", len(l.uids))
		case evExpunge:
			if ev.n == 0 || int(ev.n) > len(l.uids) {
				s.log.Warn("EXPUNGE for unknown sequence number", "seq", ev.n)
				continue
			}
			uid := l.uids[ev.n-1]
			l.uids = slices.Delete(l.uids, int(ev.n-1), int(ev.n))
			removed = append(removed, uid)
			s.log.Debug("server: EXPUNGE", "seq", ev.n, "uid", uid)
		case evFetch:
			f := ev.fetch
			s.log.Debug("server: FETCH", "seq", f.SeqNum, "uid", f.UID, "flags", flagStrings(f.Flags), "modseq", f.ModSeq)
			if f.Flags == nil {
				continue
			}
			if f.UID == 0 {
				// Not mapped through l.uids: see refreshFlags.
				if !refresh || f.ModSeq < refreshSince {
					refreshSince = f.ModSeq
				}
				refresh = true
				continue
			}
			flagUpdates = append(flagUpdates, cache.FlagUpdate{UID: uint32(f.UID), Flags: flagStrings(f.Flags), ModSeq: f.ModSeq})
			l.modseq = max(l.modseq, f.ModSeq)
		}
	}

	changed := len(flagUpdates) > 0 || len(removed) > 0
	// Flags before removals, so an update for a message expunged later in
	// the same batch is simply ignored by the cache.
	if err := flush(); err != nil {
		return err
	}
	if err := s.db.RemoveUIDs(ctx, l.folder.ID, removed); err != nil {
		return err
	}

	if exists > len(l.uids) {
		changed = true
		if err := s.fetchNew(ctx, c, l, condstore); err != nil {
			return err
		}
	} else if exists >= 0 && exists < len(l.uids) {
		s.log.Warn("EXISTS below the known message count", "exists", exists, "known", len(l.uids))
	}
	if refresh {
		n, err := s.refreshFlags(ctx, c, l, refreshSince, condstore)
		if err != nil {
			return err
		}
		changed = changed || n > 0
	}

	if err := s.db.SaveSyncState(ctx, l.folder.ID, l.folder.UIDValidity, l.modseq, l.lastUID()+1); err != nil {
		return err
	}
	if changed {
		s.notify(FolderChanged{Account: s.acct.Name, FolderID: l.folder.ID})
	}
	s.notifyUnread(ctx, l.folder.ID)
	return nil
}

// refreshFlags fetches flags by UID after unsolicited FETCH responses that
// carried only a sequence number, and reports how many changed. Those
// aren't mapped through l.uids: go-imap hands each FETCH to its handler on
// a goroutine of its own, while EXPUNGE is handled in order, so a FETCH can
// reach the events channel after an EXPUNGE the server sent after it, and
// its sequence number then points at the next message. ("* 3 FETCH (FLAGS
// (\Deleted))" then "* 3 EXPUNGE", as a client deleting a message sends,
// would mark its neighbour.) since is the lowest MODSEQ among them; with
// CONDSTORE only what changed from there is fetched, else every flag.
func (s *Syncer) refreshFlags(ctx context.Context, c *imapclient.Client, l *live, since uint64,
	condstore bool) (int, error) {
	if mb := c.Mailbox(); mb == nil || mb.NumMessages == 0 {
		return 0, nil
	}
	opts := &imap.FetchOptions{UID: true, Flags: true, ModSeq: condstore}
	if condstore && since > 1 {
		opts.ChangedSince = since - 1
	}
	var bufs []*imapclient.FetchMessageBuffer
	if err := do(c, "fetch flags", func() (err error) {
		bufs, err = c.Fetch(imap.SeqSet{{Start: 1, Stop: 0}}, opts).Collect()
		return err
	}); err != nil {
		return 0, err
	}
	old, err := s.db.Flags(ctx, l.folder.ID)
	if err != nil {
		return 0, err
	}
	var updates []cache.FlagUpdate
	for _, b := range bufs {
		if b.UID == 0 {
			continue
		}
		l.modseq = max(l.modseq, b.ModSeq)
		cur := flagStrings(b.Flags)
		if prev, ok := old[uint32(b.UID)]; ok && !slices.Equal(prev, sortedCompact(cur)) {
			updates = append(updates, cache.FlagUpdate{UID: uint32(b.UID), Flags: cur, ModSeq: b.ModSeq})
		}
	}
	return len(updates), s.db.SetFlags(ctx, l.folder.ID, updates)
}

// fetchNew fetches messages after the last known UID.
func (s *Syncer) fetchNew(ctx context.Context, c *imapclient.Client, l *live, condstore bool) error {
	msgs, err := s.fetchMessages(c, imap.UIDSet{{Start: imap.UID(l.lastUID() + 1), Stop: 0}}, condstore)
	if err != nil {
		return err
	}
	// "n:*" returns the last message even when there is nothing past n.
	msgs = slices.DeleteFunc(msgs, func(m cache.NewMessage) bool { return m.UID <= l.lastUID() })
	slices.SortFunc(msgs, func(a, b cache.NewMessage) int { return cmp.Compare(a.UID, b.UID) })
	if len(msgs) == 0 {
		return nil
	}
	if err := s.db.AddMessages(ctx, l.folder.ID, msgs); err != nil {
		return err
	}
	for _, m := range msgs {
		l.uids = append(l.uids, m.UID)
		l.modseq = max(l.modseq, m.ModSeq)
	}
	s.log.Info("new mail", "count", len(msgs))
	s.notifyNew(msgs)
	s.kickPrefetch()
	return nil
}

// setBaseline records INBOX's UIDNEXT the first time it is selected in
// this process (and again if UIDVALIDITY changes). Only messages at or above
// it count as newly arrived: mail already there when the program started
// doesn't notify, however far the first sync got before a disconnect.
func (s *Syncer) setBaseline(sel *imap.SelectData) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.baselineValidity != sel.UIDValidity {
		s.baselineValidity = sel.UIDValidity
		s.baselineUID = uint32(sel.UIDNext)
	}
}

// notifyNew reports messages that arrived after the baseline.
func (s *Syncer) notifyNew(msgs []cache.NewMessage) {
	s.mu.Lock()
	baseline := s.baselineUID
	s.mu.Unlock()
	for _, m := range msgs {
		if m.UID < baseline {
			continue
		}
		s.notify(NewMail{
			Account:  s.acct.Name,
			UID:      m.UID,
			Envelope: m.Envelope,
			Seen:     slices.Contains(m.Flags, string(imap.FlagSeen)),
		})
	}
}

func (s *Syncer) notifyUnread(ctx context.Context, folderID int64) {
	if s.opts.Notify == nil {
		return
	}
	n, err := s.db.UnreadCount(ctx, folderID)
	if err != nil {
		s.log.Warn("unread count", "err", err)
		return
	}
	s.notify(UnreadChanged{Account: s.acct.Name, Unread: n})
}
