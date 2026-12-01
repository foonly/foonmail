package main

import (
	"bytes"
	"io"
	"net"
	"regexp"
	"sync"
)

// redactWriter is the protocol log for -debug, of what the client sends.
// It works line by line and hides credentials: the arguments of LOGIN and
// AUTHENTICATE commands, and the line after one that ends in a literal ({n}
// or {n+}), which is how a password with special characters is sent.
//
// It must see only the client's side: with a synchronizing literal the
// server's "+" continuation comes between the LOGIN line and the password,
// and would take the password's redaction (see debugConn).
type redactWriter struct {
	mu         sync.Mutex
	w          io.Writer
	buf        []byte
	redactNext bool
	plain      bool // the server's side: lines are passed on as they are
}

var (
	authLine   = regexp.MustCompile(`(?i)^(\S+ (?:UID )?(?:LOGIN|AUTHENTICATE))( .*)$`)
	literalEnd = regexp.MustCompile(`\{\d+\+?\}\r?$`)
)

func newRedactWriter(w io.Writer) *redactWriter { return &redactWriter{w: w} }

// newLineWriter passes on whole lines, so they don't interleave with the
// other side's.
func newLineWriter(w io.Writer) *redactWriter { return &redactWriter{w: w, plain: true} }

// debugConn logs a connection's traffic with one writer per direction.
type debugConn struct {
	net.Conn
	in, out io.Writer // from the server, from the client
}

func (c *debugConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		_, _ = c.in.Write(p[:n])
	}
	return n, err
}

func (c *debugConn) Write(p []byte) (int, error) {
	_, _ = c.out.Write(p)
	return c.Conn.Write(p)
}

func (r *redactWriter) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, p...)
	for {
		i := bytes.IndexByte(r.buf, '\n')
		if i < 0 {
			break
		}
		line := string(r.buf[:i])
		r.buf = r.buf[i+1:]
		if _, err := io.WriteString(r.w, r.redact(line)+"\n"); err != nil {
			return len(p), err
		}
	}
	return len(p), nil
}

func (r *redactWriter) redact(line string) string {
	if r.plain {
		return line
	}
	if r.redactNext {
		r.redactNext = literalEnd.MatchString(line)
		return "<redacted>"
	}
	if m := authLine.FindStringSubmatch(line); m != nil {
		r.redactNext = literalEnd.MatchString(line)
		return m[1] + " <redacted>"
	}
	return line
}
