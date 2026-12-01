package imapsync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"foonmail/internal/cache"
	"foonmail/internal/render"
)

var (
	// ErrOffline means the account's folder connection is down.
	ErrOffline = errors.New("account is offline")
	// ErrNotFound means the folder or message doesn't exist (any more).
	ErrNotFound = errors.New("not found")
)

// FolderChanged reports that the cache's copy of a folder changed, so a
// list showing it should reload.
type FolderChanged struct {
	Account  string
	FolderID int64
}

func (FolderChanged) isEvent() {}

type reqKind int

const (
	reqSync reqKind = iota
	reqFetch
	reqFlags
	reqAppend
	reqDelete
	reqMove
	reqCreateFolder
	reqDeleteFolder
)

// request is work for the folder connection, from the GUI by way of the
// daemon's D-Bus service.
type request struct {
	kind        reqKind
	folderID    int64
	uids        []uint32
	add, remove []string
	specialUse  string // reqAppend: the folder, by special-use flag
	dest        int64  // reqMove: the destination folder
	raw         []byte
	name        string // reqCreateFolder: the new folder's name, "/" between levels
	reply       chan reqResult
}

type reqResult struct {
	messageID int64
	err       error
}

// AccountID is the cache id of the Syncer's account.
func (s *Syncer) AccountID() int64 { return s.accountID }

// SyncFolder syncs a folder now, such as one the GUI just opened.
func (s *Syncer) SyncFolder(ctx context.Context, folderID int64) error {
	return s.request(ctx, request{kind: reqSync, folderID: folderID}).err
}

// FetchBody makes sure a message's raw content is in the cache and returns
// its message id. A message already fetched is answered from the cache,
// so this works offline for anything read before.
func (s *Syncer) FetchBody(ctx context.Context, folderID int64, uid uint32) (int64, error) {
	if id, err := s.db.Location(ctx, folderID, uid); err == nil {
		if raw, err := s.db.Raw(ctx, id); err == nil && raw != nil {
			return id, nil
		}
	}
	if err := s.FetchBodies(ctx, folderID, []uint32{uid}); err != nil {
		return 0, err
	}
	return s.db.Location(ctx, folderID, uid)
}

// FetchBodies makes sure the raw content of several messages in a folder
// is in the cache, with one SELECT and as few FETCHes as their size allows,
// such as all of a conversation at once. Messages already fetched are
// skipped. Those that can't be fetched are named in an ErrNotFound error
// after the others are stored.
func (s *Syncer) FetchBodies(ctx context.Context, folderID int64, uids []uint32) error {
	sts, err := s.db.BodyStates(ctx, folderID, uids)
	if err != nil {
		return err
	}
	if len(sts) == len(uids) && !slices.ContainsFunc(sts, func(st cache.BodyState) bool { return !st.Fetched }) {
		return nil
	}
	return s.request(ctx, request{kind: reqFetch, folderID: folderID, uids: uids}).err
}

// SetFlags adds and removes flags on messages, on the server and in the
// cache, such as \Seen when a message is read.
func (s *Syncer) SetFlags(ctx context.Context, folderID int64, uids []uint32, add, remove []string) error {
	if len(uids) == 0 || (len(add) == 0 && len(remove) == 0) {
		return nil
	}
	return s.request(ctx, request{kind: reqFlags, folderID: folderID, uids: uids, add: add, remove: remove}).err
}

func (s *Syncer) request(ctx context.Context, req request) reqResult {
	req.reply = make(chan reqResult, 1)
	select {
	case s.requests <- req:
	case <-ctx.Done():
		return reqResult{err: ctx.Err()}
	}
	select {
	case r := <-req.reply:
		return r
	case <-ctx.Done():
		return reqResult{err: ctx.Err()}
	}
}

// handleRequest runs a request on the folder connection. It leaves no
// folder selected.
func (s *Syncer) handleRequest(ctx context.Context, c *imapclient.Client, req request, condstore bool) reqResult {
	switch req.kind {
	case reqAppend:
		return reqResult{err: s.appendMessage(ctx, c, req, condstore)}
	case reqCreateFolder:
		id, err := s.createFolder(ctx, c, req.name)
		return reqResult{messageID: id, err: err}
	case reqDeleteFolder:
		return reqResult{err: s.deleteFolder(ctx, c, req.folderID)}
	}
	f, err := s.db.FolderByID(ctx, req.folderID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && f.AccountID != s.accountID) {
		return reqResult{err: fmt.Errorf("folder %d: %w", req.folderID, ErrNotFound)}
	}
	if err != nil {
		return reqResult{err: err}
	}
	readOnly := req.kind != reqFlags && req.kind != reqDelete && req.kind != reqMove
	sel, err := selectFolder(c, f.Name, readOnly, condstore)
	if err != nil {
		return reqResult{err: err}
	}
	defer do(c, "unselect", func() error { return c.Unselect().Wait() })

	if req.kind != reqSync && f.UIDValidity != 0 && f.UIDValidity != sel.UIDValidity {
		res, err := s.syncSelected(ctx, c, f, sel, condstore)
		if err != nil {
			return reqResult{err: err}
		}
		s.notifyFolder(f.ID, res)
		return reqResult{err: fmt.Errorf("folder %s UIDVALIDITY changed: %w", f.Name, ErrNotFound)}
	}

	switch req.kind {
	case reqSync:
		res, err := s.syncSelected(ctx, c, f, sel, condstore)
		if err != nil {
			return reqResult{err: err}
		}
		s.log.Info("folder synced on request", "folder", f.Name, "messages", len(res.uids), "new", len(res.added),
			"gone", len(res.removed), "flag_changes", res.flagChanges)
		s.notifyFolder(f.ID, res)
		return reqResult{}

	case reqFetch:
		return reqResult{err: s.fetchBodies(ctx, c, f, sel, req.uids, condstore)}

	case reqMove:
		return reqResult{err: s.moveMessages(ctx, c, f, req, condstore)}

	case reqDelete:
		err := s.deleteMessages(ctx, c, f, req.uids)
		if err == nil {
			s.notify(FolderChanged{Account: s.acct.Name, FolderID: f.ID})
		}
		return reqResult{err: err}

	case reqFlags:
		err := s.storeFlags(ctx, c, f, req)
		if err == nil {
			s.notify(FolderChanged{Account: s.acct.Name, FolderID: f.ID})
		}
		return reqResult{err: err}
	}
	return reqResult{err: errors.New("unknown request")}
}

// fetchBodies stores the raw content of the selected folder's messages at
// uids, skipping those already stored.
func (s *Syncer) fetchBodies(ctx context.Context, c *imapclient.Client, f cache.Folder, sel *imap.SelectData,
	uids []uint32, condstore bool) error {
	sts, err := s.db.BodyStates(ctx, f.ID, uids)
	if err != nil {
		return err
	}
	// Some messages may be newer than the cache's copy of the folder.
	if len(sts) < len(uids) {
		res, err := s.syncSelected(ctx, c, f, sel, condstore)
		if err != nil {
			return err
		}
		s.notifyFolder(f.ID, res)
		if sts, err = s.db.BodyStates(ctx, f.ID, uids); err != nil {
			return err
		}
	}
	var missing []uint32
	for _, uid := range uids {
		if !slices.ContainsFunc(sts, func(st cache.BodyState) bool { return st.UID == uid }) {
			missing = append(missing, uid)
		}
	}
	sts = slices.DeleteFunc(sts, func(st cache.BodyState) bool { return st.Fetched })

	for len(sts) > 0 {
		n, size := 0, int64(0)
		for n < len(sts) && n < fetchBodiesChunk && (n == 0 || size+sts[n].Size <= fetchBodiesBytes) {
			size += sts[n].Size
			n++
		}
		chunk := sts[:n]
		sts = sts[n:]
		got, err := s.fetchRaw(ctx, c, f, chunk, size)
		if err != nil {
			return err
		}
		for _, st := range chunk {
			if !got[st.UID] {
				missing = append(missing, st.UID)
			}
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return fmt.Errorf("%s uid %v: the server returned no body: %w", f.Name, missing, ErrNotFound)
	}
	return nil
}

const (
	// fetchBodiesChunk and fetchBodiesBytes bound one FETCH of bodies, so
	// a long batch stores what it got as it goes.
	fetchBodiesChunk = 25
	fetchBodiesBytes = 8 << 20
	// minBodyRate is the slowest download a body FETCH is given time for,
	// on top of commandTimeout, so a big message on a slow link isn't
	// given up on (and the connection closed) every time it's opened.
	minBodyRate = 64 << 10 // bytes per second
)

// fetchRaw FETCHes the bodies of the selected folder's messages and stores
// them, reporting which UIDs it got. size is their total RFC822.SIZE.
func (s *Syncer) fetchRaw(ctx context.Context, c *imapclient.Client, f cache.Folder, msgs []cache.BodyState,
	size int64) (map[uint32]bool, error) {
	ids := make(map[uint32]int64, len(msgs))
	set := make([]imap.UID, len(msgs))
	for i, st := range msgs {
		ids[st.UID] = st.ID
		set[i] = imap.UID(st.UID)
	}
	section := &imap.FetchItemBodySection{Peek: true} // Peek: reading isn't the same as opening
	timeout := commandTimeout + time.Duration(size/minBodyRate)*time.Second
	start := time.Now()
	var bufs []*imapclient.FetchMessageBuffer
	if err := doWithin(c, "fetch body", timeout, func() (err error) {
		bufs, err = c.Fetch(imap.UIDSetNum(set...),
			&imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}}).Collect()
		return err
	}); err != nil {
		return nil, err
	}
	got := make(map[uint32]bool, len(bufs))
	for _, b := range bufs {
		id, ok := ids[uint32(b.UID)]
		raw := b.FindBodySection(section)
		if !ok || raw == nil {
			continue
		}
		// Index what the reader will show, for body search.
		var text string
		if m, err := render.Render(raw, render.Options{}); err == nil {
			text = m.Text
		}
		if err := s.db.SetRaw(ctx, id, raw, text); err != nil {
			return got, err
		}
		got[uint32(b.UID)] = true
	}
	s.log.Debug("bodies fetched", "folder", f.Name, "count", len(got), "bytes", size, "ms", since(start))
	return got, nil
}

func (s *Syncer) storeFlags(ctx context.Context, c *imapclient.Client, f cache.Folder, req request) error {
	set := imap.UIDSetNum(toUIDs(req.uids)...)
	var updates []cache.FlagUpdate
	for _, op := range []struct {
		kind  imap.StoreFlagsOp
		flags []string
	}{{imap.StoreFlagsAdd, req.add}, {imap.StoreFlagsDel, req.remove}} {
		if len(op.flags) == 0 {
			continue
		}
		flags := make([]imap.Flag, len(op.flags))
		for i, fl := range op.flags {
			flags[i] = imap.Flag(fl)
		}
		var bufs []*imapclient.FetchMessageBuffer
		if err := do(c, "store flags", func() (err error) {
			bufs, err = c.Store(set, &imap.StoreFlags{Op: op.kind, Flags: flags}, nil).Collect()
			return err
		}); err != nil {
			return err
		}
		for _, b := range bufs {
			if b.UID != 0 && b.Flags != nil {
				updates = append(updates, cache.FlagUpdate{UID: uint32(b.UID), Flags: flagStrings(b.Flags), ModSeq: b.ModSeq})
			}
		}
	}
	return s.db.SetFlags(ctx, f.ID, updates)
}

// notifyFolder reports a folder change if a sync changed anything.
func (s *Syncer) notifyFolder(folderID int64, res syncResult) {
	if len(res.added) > 0 || len(res.removed) > 0 || res.flagChanges > 0 {
		s.notify(FolderChanged{Account: s.acct.Name, FolderID: folderID})
	}
}

// AppendSent stores a sent message in the account's \Sent folder, marked read.
func (s *Syncer) AppendSent(ctx context.Context, raw []byte) error {
	return s.request(ctx, request{kind: reqAppend, specialUse: `\Sent`, raw: raw, add: []string{`\Seen`}}).err
}

// AppendDraft stores a message in the account's \Drafts folder.
func (s *Syncer) AppendDraft(ctx context.Context, raw []byte) error {
	return s.request(ctx, request{kind: reqAppend, specialUse: `\Drafts`, raw: raw, add: []string{`\Draft`, `\Seen`}}).err
}

// appendMessage APPENDs to the folder with the request's special-use flag,
// then syncs that folder so the message shows up in the cache.
func (s *Syncer) appendMessage(ctx context.Context, c *imapclient.Client, req request, condstore bool) error {
	folders, err := s.db.Folders(ctx, s.accountID)
	if err != nil {
		return err
	}
	var f *cache.Folder
	for i := range folders {
		if folders[i].SpecialUse == req.specialUse {
			f = &folders[i]
			break
		}
	}
	if f == nil {
		return fmt.Errorf("no folder is flagged %s: %w", req.specialUse, ErrNotFound)
	}
	flags := make([]imap.Flag, len(req.add))
	for i, fl := range req.add {
		flags[i] = imap.Flag(fl)
	}
	if err := do(c, "append to "+f.Name, func() error {
		cmd := c.Append(f.Name, int64(len(req.raw)), &imap.AppendOptions{Flags: flags})
		if _, err := cmd.Write(req.raw); err != nil {
			cmd.Close()
			return err
		}
		if err := cmd.Close(); err != nil {
			return err
		}
		_, err := cmd.Wait()
		return err
	}); err != nil {
		return err
	}
	s.log.Info("appended", "folder", f.Name, "bytes", len(req.raw))

	sel, err := selectFolder(c, f.Name, true, condstore)
	if err != nil {
		return err
	}
	defer do(c, "unselect", func() error { return c.Unselect().Wait() })
	res, err := s.syncSelected(ctx, c, *f, sel, condstore)
	if err != nil {
		return err
	}
	s.notifyFolder(f.ID, res)
	return nil
}

// DeleteMessages removes messages from a folder for good, such as a draft
// that was sent or saved again.
func (s *Syncer) DeleteMessages(ctx context.Context, folderID int64, uids []uint32) error {
	if len(uids) == 0 {
		return nil
	}
	return s.request(ctx, request{kind: reqDelete, folderID: folderID, uids: uids}).err
}

// deleteMessages marks messages \Deleted and expunges exactly those with UID
// EXPUNGE. Without UIDPLUS a plain EXPUNGE would also remove anything else
// marked \Deleted in the folder, so then they are only marked.
func (s *Syncer) deleteMessages(ctx context.Context, c *imapclient.Client, f cache.Folder, uids []uint32) error {
	set := imap.UIDSetNum(toUIDs(uids)...)
	if err := do(c, "mark deleted", func() error {
		return c.Store(set, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagDeleted}, Silent: true}, nil).Close()
	}); err != nil {
		return err
	}
	caps := c.Caps()
	if !caps.Has(imap.CapUIDPlus) && !caps.Has(imap.CapIMAP4rev2) {
		s.log.Warn("no UIDPLUS: messages marked deleted but not expunged", "folder", f.Name, "uids", uids)
		return nil // the next sync records the flag
	}
	if err := do(c, "expunge", func() error { return c.UIDExpunge(set).Close() }); err != nil {
		return err
	}
	return s.db.RemoveUIDs(ctx, f.ID, uids)
}

// MoveMessages moves messages to another folder of the same account.
func (s *Syncer) MoveMessages(ctx context.Context, folderID int64, uids []uint32, dest int64) error {
	if len(uids) == 0 {
		return nil
	}
	return s.request(ctx, request{kind: reqMove, folderID: folderID, uids: uids, dest: dest}).err
}

// moveMessages MOVEs messages from the selected folder (see move for
// servers without MOVE), then syncs the destination before forgetting the
// source copies, so the cached message, body included, carries over
// instead of being dropped and fetched again.
func (s *Syncer) moveMessages(ctx context.Context, c *imapclient.Client, f cache.Folder, req request, condstore bool) error {
	dest, err := s.db.FolderByID(ctx, req.dest)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && dest.AccountID != s.accountID) {
		return fmt.Errorf("destination folder %d: %w", req.dest, ErrNotFound)
	}
	if err != nil {
		return err
	}
	if dest.ID == f.ID {
		return nil
	}
	// The INBOX connection may hear of the move and drop the source copies,
	// bodies and all, before the destination is synced here. Keep the bodies
	// aside to give back to the destination copies.
	type stashed struct {
		messageID string
		raw       []byte
	}
	const maxStashBytes = 32 << 20
	var stash []stashed
	stashBytes := 0
	for _, uid := range req.uids {
		id, err := s.db.Location(ctx, f.ID, uid)
		if err != nil {
			continue
		}
		if raw, err := s.db.Raw(ctx, id); err == nil && raw != nil && stashBytes+len(raw) <= maxStashBytes {
			if h, err := s.db.Header(ctx, id); err == nil && h.MessageID != "" {
				stash = append(stash, stashed{h.MessageID, raw})
				stashBytes += len(raw)
			}
		}
	}

	expunged, err := s.move(ctx, c, f, dest.Name, req.uids)
	if err != nil {
		return err
	}
	s.log.Info("moved", "from", f.Name, "to", dest.Name, "count", len(req.uids))

	if err := do(c, "unselect", func() error { return c.Unselect().Wait() }); err != nil {
		return err
	}
	sel, err := selectFolder(c, dest.Name, true, condstore)
	if err != nil {
		return err
	}
	res, err := s.syncSelected(ctx, c, dest, sel, condstore)
	if err != nil {
		return err
	}
	for _, st := range stash {
		id, fetched, err := s.db.FindByMessageID(ctx, dest.ID, st.messageID)
		if err != nil || fetched {
			continue
		}
		var text string
		if m, err := render.Render(st.raw, render.Options{}); err == nil {
			text = m.Text
		}
		if err := s.db.SetRaw(ctx, id, st.raw, text); err != nil {
			return err
		}
	}
	if expunged {
		if err := s.db.RemoveUIDs(ctx, f.ID, req.uids); err != nil {
			return err
		}
	}
	s.notifyFolder(dest.ID, res)
	s.notify(FolderChanged{Account: s.acct.Name, FolderID: f.ID})
	return nil
}

// move moves messages out of the selected folder f and reports whether
// they are gone from it. With MOVE that is one command. go-imap's own
// fallback without it pipelines COPY, STORE \Deleted and EXPUNGE, so a COPY
// that fails (over quota, the folder gone) still deletes the originals, and
// without UIDPLUS its plain EXPUNGE also removes whatever else in the folder
// is marked \Deleted. So here COPY has to succeed first, and the originals
// are expunged only with UID EXPUNGE; without UIDPLUS they are left marked
// \Deleted, as deleteMessages does.
func (s *Syncer) move(ctx context.Context, c *imapclient.Client, f cache.Folder, dest string,
	uids []uint32) (expunged bool, err error) {
	set := imap.UIDSetNum(toUIDs(uids)...)
	caps := c.Caps()
	if caps.Has(imap.CapMove) {
		err := do(c, "move to "+dest, func() error {
			_, err := c.Move(set, dest).Wait()
			return err
		})
		return err == nil, err
	}
	if err := do(c, "copy to "+dest, func() error {
		_, err := c.Copy(set, dest).Wait()
		return err
	}); err != nil {
		return false, err
	}
	var bufs []*imapclient.FetchMessageBuffer
	if err := do(c, "mark deleted", func() (err error) {
		bufs, err = c.Store(set, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Collect()
		return err
	}); err != nil {
		return false, err
	}
	if !caps.Has(imap.CapUIDPlus) {
		s.log.Warn("no MOVE or UIDPLUS: messages copied and marked deleted but not expunged",
			"folder", f.Name, "uids", uids)
		var updates []cache.FlagUpdate
		for _, b := range bufs {
			if b.UID != 0 && b.Flags != nil {
				updates = append(updates, cache.FlagUpdate{UID: uint32(b.UID), Flags: flagStrings(b.Flags), ModSeq: b.ModSeq})
			}
		}
		return false, s.db.SetFlags(ctx, f.ID, updates)
	}
	if err := do(c, "expunge", func() error { return c.UIDExpunge(set).Close() }); err != nil {
		return false, err
	}
	return true, nil
}
