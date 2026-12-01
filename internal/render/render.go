// Package render turns a raw message into what the reader shows: decoded
// headers, plain text (the text part, or the HTML part converted to text),
// numbered links, quoted regions and a list of attachments.
//
// Plain text is preferred. The HTML part is used when there is no text part,
// when the text part is an obvious stub ("view this email in your browser"),
// or when the caller asks for it.
package render

import (
	"bytes"
	"errors"
	"fmt"
	stdhtml "html"
	"io"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset" // decode ISO-8859-*, Windows-125x and other legacy charsets
	"github.com/emersion/go-message/mail"

	"foonmail/internal/hdr"
)

// Source says where Message.Text came from.
type Source int

const (
	SourceNone  Source = iota // no readable body
	SourcePlain               // the text/plain part
	SourceHTML                // the text/html part, converted
)

func (s Source) String() string {
	return [...]string{"none", "plain", "html"}[s]
}

// Options adjust rendering.
type Options struct {
	// PreferHTML converts the HTML part even when a usable text part exists.
	PreferHTML bool
	// LinkOffset is added to link numbers, so the messages of a conversation
	// shown together get distinct numbers: the first link is LinkOffset+1.
	LinkOffset int
	// Earlier are the links numbered in the messages shown above this one.
	// A link to the same address keeps its number, and new links are
	// numbered after them.
	Earlier []Link
	// LinkPlain numbers the web addresses in plain text like the links of
	// converted HTML and shortens long ones, for display. Text quoted in a
	// reply or edited as a draft wants them as written.
	LinkPlain bool
}

// Address is a decoded mail address.
type Address struct {
	Name, Addr string
}

func (a Address) String() string {
	if a.Name == "" {
		return a.Addr
	}
	return a.Name + " <" + a.Addr + ">"
}

// Link is a numbered link. Text marks it with "[N]" after the link text.
type Link struct {
	N   int
	URL string
}

// Attachment is a part that isn't the message body.
type Attachment struct {
	Index       int    // for AttachmentData
	Filename    string // as sent; use SafeFilename before writing it to disk
	ContentType string
	ContentID   string // for inline images referenced as cid: from HTML
	Size        int    // decoded size in bytes
	Inline      bool   // meant to be shown in the body, such as an embedded image
}

// Message is a rendered message.
type Message struct {
	Subject      string
	From, To, Cc []Address
	ReplyTo      []Address
	Bcc          []Address // only in your own copies: drafts and Sent
	InReplyTo    string    // without <>
	MessageID    string    // without <>
	References   []string  // without <>, oldest first
	Date         time.Time

	Text   string // what to show; lines starting with ">" are quoted
	Source Source
	Links  []Link // numbered links in Text
	// LinkSpans are where links are in Text: a link's text (or shortened
	// address, for plain text) and its "[N]".
	LinkSpans []TextSpan
	Quotes    []Quote // quoted regions in Text

	HasPlain, HasHTML bool
	HTML              string // the decoded HTML part, for "open in browser"
	Attachments       []Attachment

	// Warnings are problems that didn't stop rendering, such as an
	// unknown charset (the bytes are shown as they are).
	Warnings []string
}

// Render parses and renders a raw RFC 5322 message.
func Render(raw []byte, opts Options) (*Message, error) {
	m := &Message{}
	e, warn, err := readMessage(raw)
	if err != nil {
		return nil, err
	}
	if warn != "" {
		m.Warnings = append(m.Warnings, warn)
	}
	m.readHeader(&mail.Header{Header: e.Header})

	var plain, plainFormat, plainDelSp string
	var html string
	err = walkParts(e, func(p part) error {
		switch {
		case p.body && p.mediaType == "text/plain" && !m.HasPlain:
			m.HasPlain = true
			data, warn, rerr := readPart(p.r, maxBodyBytes)
			if rerr != nil {
				return fmt.Errorf("reading %s part: %w", p.mediaType, rerr)
			}
			if warn != "" {
				p.warning = warn
			}
			plain = string(data)
			plainFormat, plainDelSp = p.params["format"], p.params["delsp"]
		case p.body && p.mediaType == "text/html" && !m.HasHTML:
			m.HasHTML = true
			data, warn, rerr := readPart(p.r, maxBodyBytes)
			if rerr != nil {
				return fmt.Errorf("reading %s part: %w", p.mediaType, rerr)
			}
			if warn != "" {
				p.warning = warn
			}
			html = string(data)
		default:
			size, warn, rerr := countPart(p.r)
			if rerr != nil {
				return fmt.Errorf("reading %s part: %w", p.mediaType, rerr)
			}
			if warn != "" {
				p.warning = warn
			}
			m.Attachments = append(m.Attachments, p.attachment(len(m.Attachments), size))
		}
		if p.warning != "" {
			m.Warnings = append(m.Warnings, p.warning)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	plain = normalizeNewlines(plain)
	if strings.EqualFold(plainFormat, "flowed") {
		plain = decodeFlowed(plain, strings.EqualFold(plainDelSp, "yes"))
	}
	var conv converted
	if m.HasHTML {
		m.HTML = html
		conv = htmlToText(html, newNumberer(opts))
	}

	switch {
	case m.HasHTML && (opts.PreferHTML || !m.HasPlain || isStub(plain, conv.text) || brokenPlain(plain)):
		m.Text, m.Source, m.Links = conv.text, SourceHTML, conv.links
	case m.HasPlain:
		m.Text, m.Source = tidy(cidImage.ReplaceAllString(cleanEntities(plain), "[image]")), SourcePlain
		if opts.LinkPlain {
			m.Text, m.Links = linkifyPlain(m.Text, newNumberer(opts))
		}
	}
	m.Text, m.LinkSpans = extractSpans(expandTabs(m.Text))
	m.Quotes = findQuotes(m.Text)
	return m, nil
}

// stubPhrase matches what newsletters put in a text part instead of content.
var stubPhrase = regexp.MustCompile(`(?i)view (this|it|the) (e-?mail|message|newsletter)? ?(in|on|online|with) ` +
	`(your|a|the)? ?(web )?browser|web version|(can.?t|cannot|unable to) (display|view|see)|` +
	`html (e-?mail|version|message)|näytä selaimessa|selainversio`)

// isStub reports whether a text part is too thin to stand in for the HTML:
// empty, a short "view this in your browser" note, or a few words where
// the HTML has many times more.
func isStub(plain, htmlText string) bool {
	p := strings.TrimSpace(plain)
	if p == "" {
		return true
	}
	words := len(strings.Fields(p))
	htmlWords := len(strings.Fields(htmlText))
	return (words < 40 && stubPhrase.MatchString(p) && htmlWords > words) ||
		(words < 15 && htmlWords > 4*words)
}

// cidImage matches the stand-in Outlook writes in text for an embedded
// image: "[cid:image003.png@01DB0F2E.6C1A1D70]".
var cidImage = regexp.MustCompile(`\[cid:[^\]\s]*\]`)

// htmlEntity matches an HTML character reference: "&#8199;", "&shy;".
var htmlEntity = regexp.MustCompile(`&(#[0-9]{1,7}|#[xX][0-9a-fA-F]{1,6}|[a-zA-Z][a-zA-Z0-9]{1,7});`)

// gluedSentence matches sentences run together where tags were stripped
// without a space: "application.Check-in".
var gluedSentence = regexp.MustCompile(`\p{Ll}{2}[.!?:]\p{Lu}\p{Ll}`)

// brokenPlain reports whether a text part was made from HTML so badly the
// HTML reads better: character references left as they were (preview
// padding like "&#8199;&#847;" or "&shy;"), or the layout's indentation
// kept while sentences lost the spaces between them.
func brokenPlain(plain string) bool {
	if len(htmlEntity.FindAllStringIndex(plain, 3)) >= 3 {
		return true
	}
	indented := 0
	for _, l := range strings.Split(plain, "\n") {
		if len(l)-len(strings.TrimLeft(l, " ")) >= 16 && strings.TrimSpace(l) != "" {
			indented++
		}
	}
	return indented >= 3 && len(gluedSentence.FindAllStringIndex(plain, 2)) >= 2
}

// cleanEntities decodes character references left in a text part that has
// several, and drops the invisible padding they often are, with the
// spaces it leaves at line ends.
func cleanEntities(plain string) string {
	if len(htmlEntity.FindAllStringIndex(plain, 3)) < 3 {
		return plain
	}
	lines := strings.Split(invisible.Replace(stdhtml.UnescapeString(plain)), "\n")
	for i, l := range lines {
		if l != "-- " { // the signature separator keeps its space
			lines[i] = strings.TrimRightFunc(l, unicode.IsSpace)
		}
	}
	return strings.Join(lines, "\n")
}

func (m *Message) readHeader(h *mail.Header) {
	subj, _ := h.Subject()
	m.Subject = sanitizeHeaderLine(subj)
	m.Date, _ = h.Date()
	m.From = addresses(h, "From")
	m.To = addresses(h, "To")
	m.Cc = addresses(h, "Cc")
	m.ReplyTo = addresses(h, "Reply-To")
	m.Bcc = addresses(h, "Bcc")
	if ids := msgIDPattern.FindAllStringSubmatch(headerText(h, "In-Reply-To"), 1); len(ids) > 0 {
		m.InReplyTo = sanitizeMsgID(ids[0][1])
	}
	m.MessageID, m.References = messageIDs(h)
}

func addresses(h *mail.Header, key string) []Address {
	list, err := h.AddressList(key)
	if err != nil {
		// Malformed lists are common enough; show the raw value rather than nothing.
		if raw, _ := h.Text(key); raw != "" {
			return []Address{{Addr: sanitizeHeaderLine(raw)}}
		}
		return nil
	}
	out := make([]Address, len(list))
	for i, a := range list {
		// Senders often put an encoded word in quotes ("=?UTF-8?Q?…?="),
		// which the parser leaves alone as the standard says; decode it
		// as other mail programs do.
		out[i] = Address{Name: sanitizeHeaderLine(hdr.Decode(a.Name)), Addr: sanitizeHeaderLine(a.Address)}
	}
	return out
}

const (
	maxParts     = 512 // leaves and containers
	maxDepth     = 32  // levels of multipart
	maxBodyBytes = 10 << 20
	maxFilename  = 200
)

// part is one leaf of the MIME tree.
type part struct {
	body        bool // a candidate for the message body (inline text/plain or text/html)
	mediaType   string
	params      map[string]string
	filename    string
	contentID   string
	disposition string
	r           io.Reader
	warning     string
}

func (p part) attachment(index, size int) Attachment {
	return Attachment{
		Index:       index,
		Filename:    p.filename,
		ContentType: p.mediaType,
		ContentID:   p.contentID,
		Size:        size,
		Inline:      p.disposition == "inline" || (p.disposition == "" && p.contentID != ""),
	}
}

// readPart reads a part, up to limit bytes if limit > 0. A part cut short
// says so in the warning, so the missing end doesn't pass unnoticed.
func readPart(r io.Reader, limit int64) ([]byte, string, error) {
	if limit > 0 {
		r = io.LimitReader(r, limit+1)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		if message.IsUnknownCharset(err) || message.IsUnknownEncoding(err) {
			return data, err.Error(), nil
		}
		return nil, "", err
	}
	if limit > 0 && int64(len(data)) > limit {
		return data[:limit], fmt.Sprintf("the text is longer than %d MB; only the beginning is shown", limit>>20), nil
	}
	return data, "", nil
}

func countPart(r io.Reader) (int, string, error) {
	n, err := io.Copy(io.Discard, r)
	if err != nil {
		if message.IsUnknownCharset(err) || message.IsUnknownEncoding(err) {
			return int(n), err.Error(), nil
		}
		return 0, "", err
	}
	return int(n), "", nil
}

// walkParts calls f for every leaf part of e, in order. It stops after
// maxParts parts (containers count too) and doesn't descend below
// maxDepth levels of multipart: each level wraps another reader around
// the one above, so a deeply nested message would cost time quadratic
// in its size. A part too deep is left out.
func walkParts(e *message.Entity, f func(part) error) error {
	count := 0
	mr := e.MultipartReader()
	if mr == nil {
		return f(leafPart(e, ""))
	}
	return walkMultipart(mr, 1, &count, f)
}

func walkMultipart(mr message.MultipartReader, depth int, count *int, f func(part) error) error {
	for *count < maxParts {
		p, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			return nil
		}
		var warning string
		if err != nil {
			if !message.IsUnknownCharset(err) && !message.IsUnknownEncoding(err) {
				return err
			}
			warning = err.Error()
		}
		*count++
		if pmr := p.MultipartReader(); pmr != nil {
			if depth >= maxDepth {
				continue // too deep: skipped, its body is discarded by the next NextPart
			}
			if err := walkMultipart(pmr, depth+1, count, f); err != nil {
				return err
			}
			continue
		}
		if err := f(leafPart(p, warning)); err != nil {
			return err
		}
	}
	return nil
}

// leafPart describes a non-multipart entity, telling text meant to be
// shown from attachments the way go-message's mail reader does.
func leafPart(e *message.Entity, warning string) part {
	p := part{warning: warning, r: e.Body}
	t, _, _ := e.Header.ContentType()
	disp, _, _ := e.Header.ContentDisposition()
	if disp == "inline" || (disp != "attachment" && strings.HasPrefix(t, "text/")) {
		h := mail.InlineHeader{Header: e.Header}
		p.mediaType, p.params, _ = h.ContentType()
		p.disposition, _, _ = h.ContentDisposition()
		p.contentID = strings.Trim(h.Get("Content-Id"), "<> ")
		_, dparams, _ := h.ContentDisposition()
		p.filename = dparams["filename"]
		if p.filename == "" {
			p.filename = p.params["name"]
		}
		p.body = (p.mediaType == "text/plain" || p.mediaType == "text/html") && p.filename == ""
	} else {
		h := mail.AttachmentHeader{Header: e.Header}
		p.mediaType, p.params, _ = h.ContentType()
		p.disposition, _, _ = h.ContentDisposition()
		p.contentID = strings.Trim(h.Get("Content-Id"), "<> ")
		p.filename, _ = h.Filename()
		if p.filename == "" {
			p.filename = p.params["name"]
		}
	}
	p.mediaType = strings.ToLower(p.mediaType)
	return p
}

// readMessage parses a message's header and prepares its body for
// walkParts. An unknown charset or encoding at the top is a warning.
func readMessage(raw []byte) (*message.Entity, string, error) {
	e, err := message.Read(bytes.NewReader(raw))
	if err != nil {
		if e == nil || (!message.IsUnknownCharset(err) && !message.IsUnknownEncoding(err)) {
			return nil, "", err
		}
		return e, err.Error(), nil
	}
	return e, "", nil
}

// AttachmentData returns the decoded content of attachment index, as listed
// in Message.Attachments.
func AttachmentData(raw []byte, index int) ([]byte, error) {
	e, _, err := readMessage(raw)
	if err != nil {
		return nil, err
	}
	n := 0
	var plainSeen, htmlSeen bool
	var found []byte
	errFound := errors.New("found")
	err = walkParts(e, func(p part) error {
		switch {
		case p.body && p.mediaType == "text/plain" && !plainSeen:
			plainSeen = true
		case p.body && p.mediaType == "text/html" && !htmlSeen:
			htmlSeen = true
		default:
			if n == index {
				data, _, rerr := readPart(p.r, 0)
				if rerr != nil {
					return fmt.Errorf("reading %s part: %w", p.mediaType, rerr)
				}
				found = data
				return errFound
			}
			n++
		}
		return nil
	})
	if errors.Is(err, errFound) {
		return found, nil
	}
	if err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("no attachment %d", index)
}

// SafeFilename turns a filename chosen by the sender into one that is safe
// to create in a directory: no path, no control or format characters, no
// leading or trailing dots, bounded to maxFilename bytes.
func SafeFilename(name string) string {
	name = strings.ReplaceAll(name, `\`, "/")
	name = filepath.Base(name)
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '/' {
			return -1
		}
		return r
	}, name)
	name = strings.Trim(name, ". \t")
	if name == "" {
		return "attachment"
	}
	if len(name) > maxFilename {
		ext := filepath.Ext(name)
		if len(ext) >= maxFilename {
			ext = ""
		}
		stem := strings.TrimSuffix(name, ext)
		limit := maxFilename - len(ext)
		var b strings.Builder
		for _, r := range stem {
			if b.Len()+len(string(r)) > limit {
				break
			}
			b.WriteRune(r)
		}
		name = strings.TrimRight(b.String(), ". \t") + ext
		if name == "" || name == ext {
			return "attachment" + ext
		}
	}
	return name
}

func normalizeNewlines(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}

// tidy trims trailing spaces, collapses runs of blank lines and trims blank
// lines at both ends.
func tidy(s string) string {
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	blank := 0
	for _, l := range lines {
		if l != "-- " { // the signature separator keeps its space
			l = strings.TrimRight(l, " \t\u00a0")
		}
		if l == "" {
			blank++
			continue
		}
		if blank > 0 && len(out) > 0 {
			out = append(out, "")
		}
		blank = 0
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}

var msgIDPattern = regexp.MustCompile(`<([^<>\s]+)>`)

// messageIDs reads Message-ID and References. Strict parsing rejects IDs
// without an "@", which some systems produce; then the raw header is used,
// so replies keep their threading.
func messageIDs(h *mail.Header) (id string, refs []string) {
	id, err := h.MessageID()
	if err != nil || id == "" {
		raw, _ := h.Text("Message-Id")
		if m := msgIDPattern.FindStringSubmatch(raw); len(m) > 0 {
			id = sanitizeMsgID(m[1])
		} else {
			id = sanitizeMsgID(raw)
		}
	} else {
		id = sanitizeMsgID(id)
	}
	rawRefs, err := h.MsgIDList("References")
	if err != nil {
		raw, _ := h.Text("References")
		for _, m := range msgIDPattern.FindAllStringSubmatch(raw, -1) {
			if clean := sanitizeMsgID(m[1]); clean != "" {
				refs = append(refs, clean)
			}
		}
	} else {
		for _, r := range rawRefs {
			if clean := sanitizeMsgID(r); clean != "" {
				refs = append(refs, clean)
			}
		}
	}
	return id, refs
}

// sanitizeMsgID strips outer angle brackets and rejects any message ID
// containing whitespace, control characters, or embedded angle brackets.
func sanitizeMsgID(s string) string {
	s = strings.Trim(strings.TrimSpace(s), "<>")
	for _, r := range s {
		if r <= 0x20 || r == 0x7f || r == '<' || r == '>' {
			return ""
		}
	}
	return s
}

// sanitizeHeaderLine collapses CR/LF into spaces and strips control characters
// so decoded single-line headers (Subject, display names) cannot break out of
// header lines in downstream formats like the external editor file.
func sanitizeHeaderLine(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' {
			return ' '
		}
		if unicode.IsControl(r) && r != '\t' {
			return -1
		}
		return r
	}, s)
}

func headerText(h *mail.Header, key string) string {
	s, _ := h.Text(key)
	return s
}
