package render

import (
	"bytes"
	"encoding/base64"
	"errors"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// ErrNoHTML is returned by BrowserPage for a message without an HTML part.
var ErrNoHTML = errors.New("the message has no HTML version")

// browserHead goes before the mail's own HTML. The charset comes first,
// since the first declaration wins and the HTML is already decoded to
// UTF-8. The policy lets the page load nothing: no scripts, no remote
// images or styles (which would tell the sender it was read), no forms.
// Images embedded in the mail are inlined as data: addresses.
const browserHead = `<meta charset="utf-8">` +
	`<meta http-equiv="Content-Security-Policy" content="default-src 'none'; ` +
	`img-src data:; style-src 'unsafe-inline'; font-src data:; form-action 'none'; base-uri 'none'">` + "\n"

// BrowserPage is the message's HTML made safe to open in a web browser
// from a file: it loads nothing from the network and runs no scripts, and
// the images embedded in the mail (cid: references) are inlined. raw is
// the message m was rendered from.
func BrowserPage(m *Message, raw []byte) ([]byte, error) {
	if !m.HasHTML {
		return nil, ErrNoHTML
	}
	doc, err := html.Parse(strings.NewReader(m.HTML))
	if err != nil {
		return []byte(browserHead), nil
	}
	stripUnsafeNodes(doc)
	inlineCIDs(doc, cidResolver(m, raw))
	var buf bytes.Buffer
	if err := html.Render(&buf, doc); err != nil {
		return []byte(browserHead), nil
	}
	return []byte(browserHead + buf.String()), nil
}

// cidReference matches a cid: address in an attribute or a style sheet.
// It ends where a URL in HTML or CSS would.
var cidReference = regexp.MustCompile(`(?i)cid:([^\s"'()<>]+)`)

// cidResolver returns the data: address of the part with a Content-ID,
// or "" if there is none. Each part is read once.
func cidResolver(m *Message, raw []byte) func(id string) string {
	byID := map[string]Attachment{}
	for _, a := range m.Attachments {
		if a.ContentID != "" {
			if _, ok := byID[a.ContentID]; !ok {
				byID[a.ContentID] = a
			}
		}
	}
	done := map[string]string{}
	return func(id string) string {
		if uri, ok := done[id]; ok {
			return uri
		}
		uri := ""
		if a, ok := byID[id]; ok {
			if data, err := AttachmentData(raw, a.Index); err == nil {
				uri = "data:" + a.ContentType + ";base64," + base64.StdEncoding.EncodeToString(data)
			}
		}
		done[id] = uri
		return uri
	}
}

// inlineCIDs replaces each whole cid: reference in attribute values and
// style elements with the part it names. Matching whole references keeps
// "cid:img1" from being replaced inside "cid:img10". A reference to no
// part is left as it is, and shows as a missing image.
func inlineCIDs(n *html.Node, resolve func(string) string) {
	replace := func(s string) string {
		if !strings.Contains(strings.ToLower(s), "cid:") {
			return s
		}
		return cidReference.ReplaceAllStringFunc(s, func(ref string) string {
			if uri := resolve(ref[len("cid:"):]); uri != "" {
				return uri
			}
			return ref
		})
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		switch c.Type {
		case html.ElementNode:
			for i := range c.Attr {
				c.Attr[i].Val = replace(c.Attr[i].Val)
			}
		case html.TextNode:
			if n.Type == html.ElementNode && n.DataAtom == atom.Style {
				c.Data = replace(c.Data)
			}
		}
		inlineCIDs(c, resolve)
	}
}

func stripUnsafeNodes(n *html.Node) {
	for c := n.FirstChild; c != nil; {
		next := c.NextSibling
		if c.Type == html.ElementNode {
			switch c.DataAtom {
			case atom.Meta, atom.Base, atom.Link, atom.Script, atom.Iframe, atom.Object, atom.Embed:
				n.RemoveChild(c)
				c = next
				continue
			}
		}
		stripUnsafeNodes(c)
		c = next
	}
}

// riskyToOpen lists file types that opening could run as a program, or
// hand to one that runs it.
var riskyToOpen = map[string]bool{
	".desktop": true, ".directory": true, ".service": true,
	".sh": true, ".bash": true, ".zsh": true, ".fish": true, ".csh": true, ".ksh": true,
	".py": true, ".pyw": true, ".pl": true, ".rb": true, ".php": true, ".lua": true,
	".js": true, ".mjs": true, ".cjs": true, ".jar": true, ".jnlp": true, ".wasm": true,
	".exe": true, ".com": true, ".bat": true, ".cmd": true, ".msi": true, ".scr": true, ".ps1": true, ".vbs": true,
	".appimage": true, ".run": true, ".bin": true, ".elf": true, ".so": true, ".deb": true, ".rpm": true,
	".flatpakref": true, ".flatpakrepo": true, ".lnk": true, ".url": true,
	".html": true, ".htm": true, ".shtml": true, ".xhtml": true, ".xht": true,
	".svg": true, ".svgz": true, ".xml": true, ".xsl": true, ".xslt": true,
	".mht": true, ".mhtml": true, ".hta": true,
	".docm": true, ".xlsm": true, ".pptm": true,
}

var riskyTypes = map[string]bool{
	"application/x-desktop":                         true,
	"application/x-executable":                      true,
	"application/x-sharedlib":                       true,
	"application/x-shellscript":                     true,
	"text/x-shellscript":                            true,
	"application/x-sh":                              true,
	"application/x-csh":                             true,
	"text/x-python":                                 true,
	"application/x-perl":                            true,
	"application/x-php":                             true,
	"application/x-ruby":                            true,
	"application/x-msdownload":                      true,
	"application/x-msdos-program":                   true,
	"application/vnd.microsoft.portable-executable": true,
	"application/x-msi":                             true,
	"application/x-appimage":                        true,
	"application/java-archive":                      true,
	"text/html":                                     true,
	"application/xhtml+xml":                         true,
	"image/svg+xml":                                 true,
	"text/xml":                                      true,
	"application/xml":                               true,
	"application/javascript":                        true,
	"application/x-javascript":                      true,
	"application/ecmascript":                        true,
	"text/javascript":                               true,
}

// RiskyToOpen reports whether an attachment shouldn't be handed to the
// desktop's opener: programs and scripts, launchers, and web pages (which
// would load remote content or run scripts). Such files can still be saved.
func RiskyToOpen(a Attachment) bool {
	if riskyToOpen[strings.ToLower(filepath.Ext(SafeFilename(a.Filename)))] {
		return true
	}
	ct, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(a.ContentType)), ";")
	return riskyTypes[strings.TrimSpace(ct)]
}

// RiskyContent reports whether decoded attachment bytes look like an
// executable, launcher, script, HTML, or SVG/XML document that desktop
// openers could execute or render without a sandbox via magic-byte sniffing.
func RiskyContent(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	if bytes.HasPrefix(data, []byte("\x7fELF")) || bytes.HasPrefix(data, []byte("#!")) {
		return true
	}
	sniffed, _, _ := strings.Cut(strings.ToLower(http.DetectContentType(data)), ";")
	if riskyTypes[strings.TrimSpace(sniffed)] {
		return true
	}
	head := data
	if len(head) > 512 {
		head = head[:512]
	}
	trimmed := strings.ToLower(strings.TrimSpace(string(bytes.TrimPrefix(head, []byte("\xef\xbb\xbf")))))
	for _, prefix := range []string{"[desktop entry]", "<svg", "<!doctype html", "<html", "<script", "<?xml"} {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}
