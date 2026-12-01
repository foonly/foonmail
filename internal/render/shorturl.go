package render

import (
	"net"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

// ShortURL shortens a URL for the link list to at most max characters,
// for the long tracking links in newsletter footers. The host is never cut,
// since showing where a link really goes is the point of the list; the path
// and query are trimmed instead, ending in "…". https:// is left out as the
// expected case; any other scheme is shown. Mail links show the address.
// The full URL is still what gets opened.
func ShortURL(raw string, max int) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		if err == nil && strings.EqualFold(u.Scheme, "mailto") {
			local, domain, ok := strings.Cut(u.Opaque, "@")
			if ok {
				return truncate(visible(local)+"@"+asciiHost(domain), max)
			}
			return truncate(visible(u.Opaque), max)
		}
		return truncate(visible(raw), max)
	}
	head := displayHost(u)
	if !strings.EqualFold(u.Scheme, "https") {
		head = u.Scheme + "://" + head
	}
	rest := visible(u.EscapedPath())
	if u.RawQuery != "" {
		rest += "?" + visible(u.RawQuery)
	}
	if rest == "/" {
		rest = ""
	}
	if utf8.RuneCountInString(head+rest) <= max {
		return head + rest
	}
	budget := max - utf8.RuneCountInString(head) - 1 // room for "…"
	if budget <= 0 {
		return head + "/…"
	}
	return head + truncate(rest, budget+1)
}

// displayHost is a URL's host as the link list shows it. A host with
// letters outside ASCII is shown in its xn-- form, so one that looks like
// another (a Cyrillic "а" in "аpple.com") or reorders itself with
// direction marks can't pass for it.
func displayHost(u *url.URL) string {
	if isASCII(u.Host) {
		return u.Host
	}
	host := asciiHost(u.Hostname())
	if port := u.Port(); port != "" {
		return net.JoinHostPort(host, port)
	}
	return host
}

// asciiHost converts a host name to its xn-- form. What can't be
// converted keeps only its visible ASCII.
func asciiHost(h string) string {
	if isASCII(h) {
		return h
	}
	if a, err := idna.Punycode.ToASCII(h); err == nil && isASCII(a) {
		return a
	}
	return strings.Map(func(r rune) rune {
		if r < utf8.RuneSelf && unicode.IsPrint(r) {
			return r
		}
		return '?'
	}, h)
}

// visible drops format characters (direction overrides, zero-width
// joiners), which could make a shown address read as another.
func visible(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// truncate cuts s to at most max characters, ending in "…" if it was cut.
func truncate(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	if max <= 1 {
		return "…"
	}
	r := []rune(s)
	return string(r[:max-1]) + "…"
}
