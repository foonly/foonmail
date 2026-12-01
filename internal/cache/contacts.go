package cache

import (
	"context"
	"regexp"
	"strings"
	"time"

	"foonmail/internal/config"
)

// Correspondent is someone mail was exchanged with.
type Correspondent struct {
	Name, Addr string
	// Sent counts the messages from you that went to them; Received, the
	// messages from them.
	Sent, Received int
	Last           time.Time // the latest of those messages
}

// listAddr picks the addresses out of a stored "Name <addr>, ..." list.
// Names aren't quoted there, so one with a comma loses its first part,
// but every address is found.
var listAddr = regexp.MustCompile(`(?:([^,<>]*?)\s*<([^<>\s]+@[^<>\s]+)>|([^\s,<>]+@[^\s,<>]+))`)

func parseList(s string) []Address {
	var out []Address
	for _, m := range listAddr.FindAllStringSubmatch(s, -1) {
		if m[2] != "" {
			out = append(out, Address{Name: strings.Trim(strings.TrimSpace(m[1]), `"`), Addr: m[2]})
		} else {
			out = append(out, Address{Addr: m[3]})
		}
	}
	return out
}

// sentFolders selects the ids of an account's Sent folders (its parameter
// is the account id): the one flagged \Sent or, on a server without
// special-use flags, one with a usual name.
const sentFolders = `
	SELECT id FROM folders WHERE account_id = ? AND (special_use = '\Sent' OR (
		NOT EXISTS (SELECT 1 FROM folders s WHERE s.account_id = folders.account_id AND s.special_use = '\Sent')
		AND lower(name) IN ('sent', 'sent items', 'sent messages', 'sent mail', 'inbox.sent', 'inbox/sent')))`

// Correspondents lists everyone in an account's cached mail: the
// recipients of messages from one of own (your addresses) that are in the
// Sent folder, and the senders of the rest, excluding yourself. Each keeps
// the latest name seen with the address.
//
// Mail from you counts only from Sent: anyone can put your address in
// From, and a forged message in the inbox mustn't make its recipients
// look like people you write to.
func (d *DB) Correspondents(ctx context.Context, accountID int64, own []string) ([]Correspondent, error) {
	mine := func(addr string) bool { return config.IsOwn(own, addr) }
	rows, err := d.db.QueryContext(ctx, `
		SELECT m.from_name, m.from_addr, m.to_list, m.cc_list, m.date,
		       EXISTS (SELECT 1 FROM locations l WHERE l.message_id = m.id AND l.folder_id IN (`+sentFolders+`))
		FROM messages m
		WHERE m.account_id = ? ORDER BY m.date`, accountID, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byAddr := map[string]*Correspondent{}
	var order []string
	note := func(a Address, when time.Time, sent bool) {
		key := strings.ToLower(strings.TrimSpace(a.Addr))
		if key == "" || mine(key) {
			return
		}
		c := byAddr[key]
		if c == nil {
			c = &Correspondent{Addr: strings.TrimSpace(a.Addr)}
			byAddr[key] = c
			order = append(order, key)
		}
		if a.Name != "" && a.Name != a.Addr {
			c.Name = a.Name // rows come oldest first: the latest name wins
		}
		if sent {
			c.Sent++
		} else {
			c.Received++
		}
		if when.After(c.Last) {
			c.Last = when
		}
	}
	for rows.Next() {
		var fromName, fromAddr, to, cc string
		var date int64
		var inSent bool
		if err := rows.Scan(&fromName, &fromAddr, &to, &cc, &date, &inSent); err != nil {
			return nil, err
		}
		when := time.Unix(date, 0)
		if mine(fromAddr) {
			if !inSent {
				continue // claims to be from you, but you didn't send it from here
			}
			for _, a := range append(parseList(to), parseList(cc)...) {
				note(a, when, true)
			}
		} else {
			note(Address{Name: fromName, Addr: fromAddr}, when, false)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]Correspondent, len(order))
	for i, k := range order {
		out[i] = *byAddr[k]
	}
	return out, nil
}
