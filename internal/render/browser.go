package render

import (
	"bytes"
	"encoding/base64"
	"errors"
	"net/http"
	"path/filepath"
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
	page := sanitizeBrowserHTML(m.HTML)
	for _, a := range m.Attachments {
		if a.ContentID == "" || !strings.Contains(page, "cid:"+a.ContentID) {
			continue
		}
		data, err := AttachmentData(raw, a.Index)
		if err != nil {
			continue // shown as a missing image
		}
		uri := "data:" + a.ContentType + ";base64," + base64.StdEncoding.EncodeToString(data)
		page = strings.ReplaceAll(page, "cid:"+a.ContentID, uri)
	}
	return []byte(browserHead + page), nil
}

// sanitizeBrowserHTML strips HTML elements that can bypass CSP or initiate
// navigations/network hints (such as <meta http-equiv="refresh"> and
// <link rel="dns-prefetch">) along with active/embedded elements.
func sanitizeBrowserHTML(src string) string {
	doc, err := html.Parse(strings.NewReader(src))
	if err != nil {
		return ""
	}
	stripUnsafeNodes(doc)
	var buf bytes.Buffer
	if err := html.Render(&buf, doc); err != nil {
		return ""
	}
	return buf.String()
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
	"application/x-desktop":                        true,
	"application/x-executable":                     true,
	"application/x-sharedlib":                      true,
	"application/x-shellscript":                    true,
	"text/x-shellscript":                           true,
	"application/x-sh":                             true,
	"application/x-csh":                            true,
	"text/x-python":                                true,
	"application/x-perl":                           true,
	"application/x-php":                            true,
	"application/x-ruby":                           true,
	"application/x-msdownload":                     true,
	"application/x-msdos-program":                  true,
	"application/vnd.microsoft.portable-executable": true,
	"application/x-msi":                            true,
	"application/x-appimage":                       true,
	"application/java-archive":                     true,
	"text/html":                                    true,
	"application/xhtml+xml":                        true,
	"image/svg+xml":                                true,
	"text/xml":                                     true,
	"application/xml":                              true,
	"application/javascript":                       true,
	"application/x-javascript":                     true,
	"application/ecmascript":                       true,
	"text/javascript":                              true,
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
