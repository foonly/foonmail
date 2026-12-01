package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gioui.org/io/key"

	"foonmail/internal/compose"
)

// gatedDaemon holds sending and body fetches until gate is closed.
type gatedDaemon struct {
	*fakeDaemon
	gate chan struct{}
}

func gate(h *harness) *gatedDaemon {
	d := &gatedDaemon{fakeDaemon: h.daemon, gate: make(chan struct{})}
	h.u.daemon = d
	return d
}

func (d *gatedDaemon) Send(ctx context.Context, account string, raw []byte) (int64, error) {
	<-d.gate
	return d.fakeDaemon.Send(ctx, account, raw)
}

func (d *gatedDaemon) FetchBody(ctx context.Context, folderID int64, uid uint32) (int64, error) {
	<-d.gate
	return d.fakeDaemon.FetchBody(ctx, folderID, uid)
}

func (d *gatedDaemon) FetchBodies(ctx context.Context, folderID int64, uids []uint32) error {
	<-d.gate
	return d.fakeDaemon.FetchBodies(ctx, folderID, uids)
}

// readUnsent reads the autosave file, or fails the test.
func readUnsent(t *testing.T, path string) unsent {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var s unsent
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// writeSome starts a message with an autosave file and something in it.
func writeSome(h *harness, path string) {
	h.u.autosavePath = path
	h.u.startCompose(&compose.Draft{From: "Kim <me@example.org>", To: "bob@example.com", Body: "Hei"}, nil)
	h.u.comp.edited(h.u.now())
	h.frame()
}

// A message handed to the daemon is noted as such in its autosave before
// the call: if foonmail closes before hearing back, the next start says it
// may have gone already instead of offering it as never sent.
func TestSendingIsNotedInTheAutosave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unsent-home.json")
	h := newHarness(t)
	d := gate(h)
	writeSome(h, path)
	h.press(key.NameReturn, key.ModCtrl)
	h.eventually("noted", func() bool {
		data, _ := os.ReadFile(path)
		return bytes.Contains(data, []byte(`"Sending":true`))
	})

	h2 := newHarness(t)
	h2.u.autosavePath = path
	h2.u.restoreUnsent()
	if h2.u.mode != modeCompose || !strings.Contains(h2.u.notice, "may have gone already") {
		t.Errorf("restore: mode %v, notice %q", h2.u.mode, h2.u.notice)
	}

	close(d.gate)
	h.eventually("sent", func() bool { return h.u.mode == modeList })
	h.u.diskWork.Wait()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the autosave outlived sending: %v", err)
	}
}

// A message the daemon refused is the one being written again, and its
// autosave says so at once.
func TestRefusedSendIsUnsentAgain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unsent-home.json")
	h := newHarness(t)
	writeSome(h, path)
	h.daemon.setErr(errors.New("refused"))
	h.press(key.NameReturn, key.ModCtrl)
	h.eventually("refused", func() bool { return strings.Contains(h.u.notice, "refused") })
	h.frame()
	h.u.diskWork.Wait()
	if s := readUnsent(t, path); s.Sending || s.Draft.Body != "Hei" {
		t.Errorf("after the refusal: %+v", s)
	}
}

// Closing right after sending waits a moment for the daemon's answer, so
// the sent message's autosave goes as it would have.
func TestClosingWaitsForSending(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unsent-home.json")
	h := newHarness(t)
	d := gate(h)
	writeSome(h, path)
	h.press(key.NameReturn, key.ModCtrl)
	go func() {
		time.Sleep(50 * time.Millisecond)
		close(d.gate)
	}()
	h.u.finishUp(2 * time.Second)
	if len(h.daemon.sentMessages()) != 1 || h.u.comp != nil {
		t.Fatalf("sent %d, composer %v", len(h.daemon.sentMessages()), h.u.comp)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the autosave outlived sending: %v", err)
	}
}

// A forwarded attachment's bytes are written next to the autosave file
// once, not into it at every save, and come back with the message.
func TestAutosaveKeepsAttachmentBytesApart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "unsent-home.json")
	payload := bytes.Repeat([]byte("forwarded "), 1000)
	h := newHarness(t)
	h.u.autosavePath = path
	h.u.startCompose(&compose.Draft{From: "Kim <me@example.org>", To: "bob@example.com", Subject: "Fwd: x",
		Attachments: []compose.Attachment{{Name: "report.pdf", ContentType: "application/pdf", Data: payload}}}, nil)
	c := h.u.comp
	save := func(body string) {
		c.body.SetText(body)
		c.edited(h.u.now())
		h.u.autosave()
		h.u.diskWork.Wait()
	}
	save("one")
	save("two")

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > len(payload)/2 {
		t.Errorf("the autosave file holds the attachment: %d bytes", len(data))
	}
	s := readUnsent(t, path)
	if s.Draft.Body != "two" || len(s.Files) != 1 {
		t.Fatalf("saved %+v", s)
	}
	files, _ := os.ReadDir(path + ".files")
	if len(files) != 1 {
		t.Errorf("%d attachment files, want 1 written once", len(files))
	}

	h2 := newHarness(t)
	h2.u.autosavePath = path
	h2.u.restoreUnsent()
	atts := h2.u.comp.attachments
	if len(atts) != 1 || atts[0].Name != "report.pdf" || !bytes.Equal(atts[0].Data, payload) {
		t.Fatalf("restored attachments %+v", atts)
	}
	// Discarding it takes the attachment's file along.
	h2.press(key.NameEscape)
	h2.press(key.NameEscape)
	h2.u.diskWork.Wait()
	if _, err := os.Stat(path + ".files"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("attachment files left behind: %v", err)
	}
}

// A conversation left before its messages came isn't marked read.
func TestLeftBeforeLoadedStaysUnread(t *testing.T) {
	h := newHarness(t)
	d := gate(h)
	h.press(key.NameReturn) // Kahvi?, with Liisa's unread reply
	h.press(key.NameEscape)
	o := h.u.conv
	close(d.gate)
	h.eventually("loaded", func() bool {
		for _, p := range o.parts {
			if p.loading {
				return false
			}
		}
		return true
	})
	h.frame()
	if got := h.daemon.calls().flagged; len(got) != 0 {
		t.Errorf("marked %v", got)
	}
}
