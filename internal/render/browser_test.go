package render

import (
	"strings"
	"testing"
)

// mixedWithImage is a message with HTML that shows an embedded image, and
// an attached PDF.
func mixedWithImage() []byte {
	return []byte(strings.ReplaceAll(`From: Bob <bob@example.com>
Subject: Receipt
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary=outer

--outer
Content-Type: multipart/related; boundary=rel

--rel
Content-Type: text/html; charset=iso-8859-1

<html><head><meta charset="iso-8859-1"><script>alert(1)</script></head><body><img src="cid:logo@x"> Kiitos k=E4ynnist=E4 <img src="https://tracker.example/p.gif"></body></html>
--rel
Content-Type: image/png
Content-ID: <logo@x>
Content-Disposition: inline
Content-Transfer-Encoding: base64

iVBORw0KGgo=
--rel--

--outer
Content-Type: application/pdf; name="receipt.pdf"
Content-Disposition: attachment; filename="receipt.pdf"
Content-Transfer-Encoding: base64

JVBERi0xLjQK
--outer--
`, "\n", "\r\n"))
}

func TestBrowserPage(t *testing.T) {
	raw := []byte(strings.Replace(string(mixedWithImage()), "Content-Type: text/html; charset=iso-8859-1",
		"Content-Type: text/html; charset=iso-8859-1\r\nContent-Transfer-Encoding: quoted-printable", 1))
	m := mustRender(t, raw, Options{})
	page, err := BrowserPage(m, raw)
	if err != nil {
		t.Fatal(err)
	}
	s := string(page)
	if !strings.HasPrefix(s, `<meta charset="utf-8"><meta http-equiv="Content-Security-Policy" content="default-src 'none';`) {
		t.Errorf("page doesn't start with the charset and policy:\n%.200s", s)
	}
	if !strings.Contains(s, `src="data:image/png;base64,iVBORw0KGgo="`) || strings.Contains(s, "cid:") {
		t.Errorf("embedded image not inlined:\n%s", s)
	}
	if !strings.Contains(s, "Kiitos käynnistä") {
		t.Errorf("text not decoded to UTF-8:\n%s", s)
	}
}

func TestBrowserPageNeedsHTML(t *testing.T) {
	m := mustRender(t, raw([]string{"Content-Type: text/plain"}, "hi"), Options{})
	if _, err := BrowserPage(m, nil); err != ErrNoHTML {
		t.Errorf("err = %v", err)
	}
}

func TestRiskyToOpen(t *testing.T) {
	cases := map[Attachment]bool{
		{Filename: "receipt.pdf", ContentType: "application/pdf"}:        false,
		{Filename: "photo.JPG", ContentType: "image/jpeg"}:               false,
		{Filename: "launch.desktop", ContentType: "application/pdf"}:     true,
		{Filename: "Install.SH", ContentType: "text/plain"}:              true,
		{Filename: "page.html", ContentType: "text/html"}:                true,
		{Filename: "noext", ContentType: "application/x-executable"}:     true,
		{Filename: "../evil.AppImage", ContentType: "application/octet"}: true,
		{Filename: "drawing.svg", ContentType: "image/svg+xml"}:          true,
	}
	for a, want := range cases {
		if got := RiskyToOpen(a); got != want {
			t.Errorf("RiskyToOpen(%s, %s) = %v", a.Filename, a.ContentType, got)
		}
	}
}

func TestBrowserPageStripsMetaRefreshAndPrefetch(t *testing.T) {
	html := `<html><head>` +
		`<meta http-equiv="refresh" content="0;url=https://tracker.example/open">` +
		`<link rel="dns-prefetch" href="//tracker.example">` +
		`<base href="https://evil.example/">` +
		`<script>alert(1)</script>` +
		`<iframe src="https://evil.example"></iframe>` +
		`</head><body><p>Safe text</p></body></html>`
	m := mustRender(t, raw([]string{"Content-Type: text/html; charset=utf-8"}, html), Options{})
	page, err := BrowserPage(m, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := string(page)
	for _, bad := range []string{"http-equiv=\"refresh\"", "dns-prefetch", "<base", "<script", "<iframe"} {
		if strings.Contains(strings.ToLower(s), bad) {
			t.Errorf("BrowserPage retained %q:\n%s", bad, s)
		}
	}
	if !strings.Contains(s, "Safe text") {
		t.Errorf("BrowserPage lost body text:\n%s", s)
	}
}

func TestRiskyBypassesBlocked(t *testing.T) {
	// Trailing dot and BiDi override in filename.
	if !RiskyToOpen(Attachment{Filename: "payload.desktop.", ContentType: "application/octet-stream"}) {
		t.Error("trailing dot .desktop. should be risky")
	}
	if !RiskyToOpen(Attachment{Filename: "invoice_\u202efdp.xlsm", ContentType: "application/octet-stream"}) {
		t.Error("BiDi .xlsm should be risky")
	}
	if SafeFilename("invoice_\u202efdp.pdf") != "invoice_fdp.pdf" {
		t.Errorf("SafeFilename kept BiDi rune: %q", SafeFilename("invoice_\u202efdp.pdf"))
	}
	// Content sniffing catches magic-byte payloads regardless of filename/MIME.
	for _, payload := range []string{
		"[Desktop Entry]\nExec=sh\n",
		"#!/bin/sh\nid\n",
		"\x7fELF\x02\x01",
		"<html><script>alert(1)</script></html>",
		"<svg xmlns='http://www.w3.org/2000/svg'></svg>",
	} {
		if !RiskyContent([]byte(payload)) {
			t.Errorf("RiskyContent missed %q", payload)
		}
	}
	if RiskyContent([]byte("%PDF-1.4 hello")) {
		t.Error("PDF flagged as risky content")
	}
}

func TestBrowserPageCIDPrefixes(t *testing.T) {
	raw := []byte(strings.ReplaceAll(`From: Bob <bob@example.com>
MIME-Version: 1.0
Content-Type: multipart/related; boundary=rel

--rel
Content-Type: text/html

<style>p{background:url(cid:img10)}</style><img src="cid:img1"><img src="CID:img10"><img src="cid:gone">
--rel
Content-Type: image/png
Content-ID: <img1>
Content-Transfer-Encoding: base64

AAAA
--rel
Content-Type: image/gif
Content-ID: <img10>
Content-Transfer-Encoding: base64

BBBB
--rel--
`, "\n", "\r\n"))
	m := mustRender(t, raw, Options{})
	page, err := BrowserPage(m, raw)
	if err != nil {
		t.Fatal(err)
	}
	s := string(page)
	for _, want := range []string{
		`<img src="data:image/png;base64,AAAA"/>`,
		`<img src="data:image/gif;base64,BBBB"/>`,
		`url(data:image/gif;base64,BBBB)`,
		`<img src="cid:gone"/>`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %s in:\n%s", want, s)
		}
	}
}
