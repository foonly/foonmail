package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"gioui.org/layout"
	"gioui.org/op"

	"foonmail/internal/cache"
	"foonmail/internal/compose"
)

// autosaveDelay is how long typing must pause before the message being
// written is saved locally.
const autosaveDelay = 2 * time.Second

// unsent is the message being written, kept on disk in case foonmail is
// closed or crashes before it is sent or saved to Drafts.
type unsent struct {
	Draft compose.Draft // attachments without their bytes: see Files
	// Files holds the bytes of attachments that have no file of their own
	// (forwarded ones), by attachment index, each written once next to the
	// autosave file rather than into it at every save.
	Files     map[int]string `json:",omitempty"`
	Answering *cache.Entry   `json:",omitempty"` // the message replied to
	DraftOf   *cache.Entry   `json:",omitempty"` // the stored draft being continued
	Saved     time.Time
	// Sending is set while the message is with the daemon, to send or to
	// save to Drafts. Found on start, foonmail closed before hearing back:
	// it may have gone already.
	Sending bool `json:",omitempty"`
}

// autosaveStore is where one composer's message is kept. Snapshots are
// taken on the UI goroutine and written on others; gen orders them, so a
// slow write can't replace a newer one, and once the message is done with
// nothing more is written.
type autosaveStore struct {
	path   string
	gen    atomic.Uint64 // the newest snapshot taken
	closed atomic.Bool   // sent, saved to Drafts or discarded

	mu      sync.Mutex       // held while the files are written or removed
	written uint64           // the snapshot on disk
	spilled map[*byte]string // attachment bytes already in a file, by their data
}

func newAutosaveStore(path string) *autosaveStore {
	return &autosaveStore{path: path, spilled: map[*byte]string{}}
}

// files is the directory that holds attachment bytes.
func (s *autosaveStore) files() string { return s.path + ".files" }

// write puts snapshot gen on disk unless a newer one was taken meanwhile
// or the message is done with.
func (s *autosaveStore) write(gen uint64, snap unsent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed.Load() || gen < s.gen.Load() || gen <= s.written {
		return nil
	}
	atts := snap.Draft.Attachments
	for i, a := range atts {
		if a.Path != "" || a.Data == nil {
			continue
		}
		var p string
		if len(a.Data) > 0 {
			p = s.spilled[&a.Data[0]]
		}
		if p == "" {
			var err error
			if p, err = s.spill(a.Data); err != nil {
				return err
			}
			if len(a.Data) > 0 {
				s.spilled[&a.Data[0]] = p
			}
		}
		if snap.Files == nil {
			snap.Files = map[int]string{}
		}
		snap.Files[i] = p
		atts[i].Data = nil
	}
	data, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	if err := writeAtomic(s.path, data); err != nil {
		return err
	}
	s.written = gen
	return nil
}

// spill writes an attachment's bytes to a file of their own.
func (s *autosaveStore) spill(data []byte) (string, error) {
	if err := os.MkdirAll(s.files(), 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(s.files(), "attachment-*")
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// remove deletes what was kept, after any write under way.
func (s *autosaveStore) remove() error {
	s.closed.Store(true)
	s.mu.Lock()
	defer s.mu.Unlock()
	err := os.Remove(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if rerr := os.RemoveAll(s.files()); err == nil {
		err = rerr
	}
	return err
}

// snapshot is the message being written as autosave keeps it, numbered.
// The attachment bytes are shared with the composer, which never changes
// them.
func (c *composer) snapshot(now time.Time, sending bool) (uint64, unsent) {
	c.dirty = false
	d := c.draft()
	d.Attachments = append([]compose.Attachment(nil), d.Attachments...)
	return c.store.gen.Add(1), unsent{Draft: *d, Answering: c.answering, DraftOf: c.draftOf, Saved: now, Sending: sending}
}

// autosaveDue saves the message once typing has paused, and otherwise asks
// for a frame when it will have.
func (u *ui) autosaveDue(gtx layout.Context) {
	c := u.comp
	if c == nil || !c.dirty || c.store == nil {
		return
	}
	due := c.editedAt.Add(autosaveDelay)
	if u.now().Before(due) {
		gtx.Execute(op.InvalidateCmd{At: due})
		return
	}
	u.autosave()
}

// autosave writes the message being written to the autosave file in the
// background, if it changed since the last time.
func (u *ui) autosave() {
	c := u.comp
	if c == nil || !c.dirty || c.store == nil {
		return
	}
	gen, snap := c.snapshot(u.now(), c.sending)
	u.diskWork.Add(1)
	go func() {
		defer u.diskWork.Done()
		if err := c.store.write(gen, snap); err != nil {
			u.post(func() { u.autosaveFailed(c, err) })
		}
	}()
}

// autosaveNow writes the message being written before foonmail closes.
func (u *ui) autosaveNow() {
	c := u.comp
	if c == nil || !c.dirty || c.store == nil {
		return
	}
	gen, snap := c.snapshot(u.now(), c.sending)
	if err := c.store.write(gen, snap); err != nil {
		u.log.Warn("keeping a copy of the message being written", "err", err)
	}
}

// autosaveFailed keeps the change to be saved again after the next pause.
func (u *ui) autosaveFailed(c *composer, err error) {
	u.log.Warn("keeping a copy of the message being written", "err", err)
	if u.comp != c {
		return
	}
	c.dirty, c.editedAt = true, u.now()
	u.notice = "Couldn't keep a copy of this message on disk: " + err.Error()
}

// submitting notes that the message is going to the daemon, sent or saved
// to Drafts, and has the autosave say so before the call, so a copy found
// on the next start isn't taken for one never sent. The returned func
// writes that note; it runs in the goroutine making the call.
func (u *ui) submitting(c *composer) func() {
	c.sending = true
	if c.store == nil {
		return func() {}
	}
	gen, snap := c.snapshot(u.now(), true)
	return func() {
		if err := c.store.write(gen, snap); err != nil {
			u.log.Warn("noting the message being sent", "err", err)
		}
	}
}

// notSubmitted is called when the daemon refused the message: it is the
// one being written again, and saved as such at once.
func (u *ui) notSubmitted(c *composer) {
	c.sending = false
	if c.store != nil && u.comp == c {
		c.dirty, c.editedAt = true, u.now().Add(-autosaveDelay)
	}
}

// removeAutosave deletes the autosave file once its message has been
// sent, saved to Drafts or discarded.
func (u *ui) removeAutosave(c *composer) {
	if c.store == nil {
		return
	}
	c.store.closed.Store(true) // before returning: no later write lands
	u.diskWork.Add(1)
	go func() {
		defer u.diskWork.Done()
		if err := c.store.remove(); err != nil {
			u.log.Warn("removing the autosaved message", "err", err)
		}
	}()
}

// finishUp is foonmail closing: a message handed to the daemon gets a
// moment to be confirmed, so its autosave goes as it would have, then
// what was typed since the last autosave is written. Both wait at most
// limit.
func (u *ui) finishUp(limit time.Duration) {
	deadline := time.After(limit)
	waitFor := func(wg *sync.WaitGroup, drain bool) {
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		for {
			select {
			case f := <-u.results:
				if drain {
					f()
				}
			case <-done:
				if drain {
					u.drain()
				}
				return
			case <-deadline:
				return
			}
		}
	}
	waitFor(&u.calls, true)
	u.autosaveNow()
	waitFor(&u.diskWork, false)
}

// restoreUnsent opens the message that was being written when foonmail
// last closed, if there is one, in the account it was written from.
func (u *ui) restoreUnsent() {
	candidates := u.accounts
	if len(candidates) == 0 { // only the account set up directly, as in tests
		candidates = []*account{{cfg: u.account, id: u.accountID, own: u.own, sent: u.sent, inbox: u.folder, autosavePath: u.autosavePath}}
	}
	for _, a := range candidates {
		if a.autosavePath == "" {
			continue
		}
		data, err := os.ReadFile(a.autosavePath)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		var s unsent
		if err == nil {
			err = json.Unmarshal(data, &s)
		}
		for i, p := range s.Files {
			if err != nil {
				break
			}
			if i < 0 || i >= len(s.Draft.Attachments) {
				continue
			}
			var b []byte
			if b, err = os.ReadFile(p); err == nil {
				s.Draft.Attachments[i].Data = b
			}
		}
		if err != nil {
			u.log.Warn("reading the autosaved message", "path", a.autosavePath, "err", err)
			u.notice = "Couldn't restore the message you were writing: see " + a.autosavePath
			continue
		}
		if a.id != u.accountID {
			u.useAccount(a)
			u.showFolder(a.inbox)
		}
		u.startCompose(&s.Draft, s.Answering)
		c := u.comp
		c.draftOf = s.DraftOf
		// The bytes are on disk already: later saves point at the same files.
		for i, p := range s.Files {
			if i >= 0 && i < len(s.Draft.Attachments) && c.store != nil {
				if b := s.Draft.Attachments[i].Data; len(b) > 0 {
					c.store.spilled[&b[0]] = p
				}
			}
		}
		// Nothing of it is saved anywhere else, so Esc asks before throwing it away.
		c.initial = compose.Draft{}
		c.returnTo = modeList
		when := s.Saved.Local().Format("Mon 15:04")
		if s.Sending {
			u.notice = "Restored a message that was being sent or saved when foonmail closed (" + when +
				"): it may have gone already, so check Sent and Drafts before sending it again"
		} else {
			u.notice = "Restored the message you were writing (from " + when + ")"
		}
		return // one at a time; another comes back next start
	}
}

// writeAtomic replaces path with data, so a crash mid-write leaves the
// previous copy.
func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".unsent-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}
