package main

import (
	"fmt"
	"image"
	"image/color"
	"strings"

	"gioui.org/font"
	"gioui.org/gesture"
	"gioui.org/io/event"
	"gioui.org/io/key"
	"gioui.org/io/pointer"
	"gioui.org/io/system"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"foonmail/internal/render"
)

const (
	listHints = "j/k move · Shift+j/k or Space mark · Enter open · c or ← folders · Tab next account · m new · v move to · r reply all · R reply · f forward · a archive · s junk · d trash · N read/unread · ! flag · u unread only · / filter · Shift+F mail filters · ? all keys"
	viewHints = "Esc back · j/k or →/← conversations · n/p or ↑/↓ messages · r reply all · R reply · f forward · a archive · s junk · d trash · v move to · ! flag · h quotes and signatures · number + Enter opens a link · o/w open/save attachment · b HTML in browser · Shift+F mail filters · ? all keys"
)

// layout handles each mode's events right before drawing it: Gio drops
// focus at the end of a frame from any tag that didn't register a
// FocusFilter during that frame, so the mode that ends up on screen must
// handle its events in the same frame (see the list prototype's test).
func (u *ui) layout(gtx layout.Context) {
	u.rowH = gtx.Dp(30)
	u.globalKeys(gtx)
	u.backToResults()
	paint.Fill(gtx.Ops, u.th.Bg)
	// Handle the current mode's events; if that switches mode, handle the
	// new mode's too, so whichever mode this frame ends in has registered
	// its focus filter.
	for range 3 {
		m := u.mode
		switch m {
		case modeList:
			u.updateList(gtx)
			// The pane may have opened just now; its handling must run in this
			// frame too so it keeps the focus it was given.
			if u.pane.open {
				u.updateFolderPane(gtx)
			}
		case modeView:
			u.updateView(gtx)
		case modeCompose:
			u.updateCompose(gtx)
		case modeFilters:
			u.updateFilters(gtx)
		case modeHelp:
			u.updateHelp(gtx)
		}
		if u.mode == m {
			break
		}
	}
	switch u.mode {
	case modeList:
		u.layoutList(gtx)
	case modeView:
		u.layoutView(gtx)
	case modeCompose:
		u.layoutCompose(gtx)
	case modeFilters:
		u.layoutFilters(gtx)
	case modeHelp:
		u.layoutHelp(gtx)
	}
	u.releaseTextFocus(gtx)
	if u.focusReq != nil {
		gtx.Execute(key.FocusCmd{Tag: u.focusReq})
		u.focusReq = nil
	}
}

// releaseTextFocus gives the keyboard back to the conversation view when a
// message's text has focus but nothing selected. Clicking into the text
// focuses it (it needs focus for Ctrl+C), and while focused it takes the
// arrow and paging keys. A drag keeps focus, and so does a selection, so
// copying works; the first arrow press clears the selection and the next
// one navigates again.
func (u *ui) releaseTextFocus(gtx layout.Context) {
	for {
		ev, ok := gtx.Event(pointer.Filter{Target: u.viewPtr, Kinds: pointer.Press | pointer.Release | pointer.Cancel})
		if !ok {
			break
		}
		if pe, ok := ev.(pointer.Event); ok {
			u.pressing = pe.Kind == pointer.Press
		}
	}
	if u.mode != modeView || u.conv == nil || u.pressing {
		return
	}
	for _, p := range u.conv.parts {
		if gtx.Focused(&p.body) && p.body.SelectionLen() == 0 {
			gtx.Execute(key.FocusCmd{})
		}
	}
}

func (u *ui) globalKeys(gtx layout.Context) {
	for {
		ev, ok := gtx.Event(key.Filter{Name: "Q", Required: key.ModCtrl}, key.Filter{Name: key.NameF1})
		if !ok {
			return
		}
		ke, ok := ev.(key.Event)
		if !ok || ke.State != key.Press {
			continue
		}
		switch {
		case ke.Name == key.NameF1:
			u.openHelp()
		default:
			if w := u.w.Load(); w != nil {
				w.Perform(system.ActionClose)
			}
		}
	}
}

// List

func (u *ui) updateList(gtx layout.Context) {
	t := u.listTag
	for {
		ev, ok := gtx.Event(
			key.FocusFilter{Target: t},
			// Shift with a move marks the range moved over.
			key.Filter{Focus: t, Name: "J", Optional: key.ModShift},
			key.Filter{Focus: t, Name: "K", Optional: key.ModShift},
			key.Filter{Focus: t, Name: key.NameDownArrow, Optional: key.ModShift},
			key.Filter{Focus: t, Name: key.NameUpArrow, Optional: key.ModShift},
			key.Filter{Focus: t, Name: key.NamePageDown, Optional: key.ModShift},
			key.Filter{Focus: t, Name: key.NamePageUp, Optional: key.ModShift},
			key.Filter{Focus: t, Name: key.NameHome, Optional: key.ModShift},
			key.Filter{Focus: t, Name: key.NameEnd, Optional: key.ModShift},
			key.Filter{Focus: t, Name: key.NameSpace},
			key.Filter{Focus: t, Name: "V"},
			key.Filter{Focus: t, Name: "=", Optional: key.ModShift},
			key.Filter{Focus: t, Name: "*", Optional: key.ModShift},
			key.Filter{Focus: t, Name: key.NameReturn},
			key.Filter{Focus: t, Name: key.NameEnter},
			key.Filter{Focus: t, Name: "N", Required: key.ModShift},
			key.Filter{Focus: t, Name: "U"},
			key.Filter{Focus: t, Name: "!", Optional: key.ModShift},
			key.Filter{Focus: t, Name: "C"},
			key.Filter{Focus: t, Name: key.NameLeftArrow},
			key.Filter{Focus: t, Name: "/", Optional: key.ModShift},
			key.Filter{Focus: t, Name: "A"},
			key.Filter{Focus: t, Name: "S"},
			key.Filter{Focus: t, Name: "D"},
			key.Filter{Focus: t, Name: key.NameDeleteForward},
			key.Filter{Focus: t, Name: "M"},
			key.Filter{Focus: t, Name: "R", Optional: key.ModShift},
			key.Filter{Focus: t, Name: "G"},
			key.Filter{Focus: t, Name: "F", Optional: key.ModShift},
			key.Filter{Focus: t, Name: "?", Optional: key.ModShift},
			key.Filter{Focus: t, Name: key.NameEscape},
			key.Filter{Focus: t, Name: "Q"},
			key.Filter{Focus: t, Name: key.NameTab, Optional: key.ModShift},
		)
		if !ok {
			break
		}
		ke, ok := ev.(key.Event)
		if !ok || ke.State != key.Press {
			continue
		}
		if ke.Name != "D" && ke.Name != key.NameDeleteForward {
			u.pendingDelete = ""
		}
		page := max(1, u.viewH/u.rowH-1)
		if ke.Name == "?" {
			u.openHelp()
			continue
		}
		if u.showingResults() {
			u.resultKey(ke, page)
			continue
		}
		// goTo moves the selection; with Shift it marks the rows on the way.
		goTo := u.moveTo
		if ke.Modifiers.Contain(key.ModShift) {
			goTo = u.extendTo
		} else {
			u.anchor = -1
		}
		switch ke.Name {
		case key.NameTab:
			if ke.Modifiers.Contain(key.ModShift) {
				u.switchAccount(-1)
			} else {
				u.switchAccount(1)
			}
		case "J", key.NameDownArrow:
			goTo(u.sel + 1)
		case "K", key.NameUpArrow:
			goTo(u.sel - 1)
		case key.NamePageDown:
			goTo(u.sel + page)
		case key.NamePageUp:
			goTo(u.sel - page)
		case key.NameHome, "=":
			goTo(0)
		case key.NameEnd, "*":
			goTo(len(u.view) - 1)
		case key.NameSpace:
			u.toggleMark(u.sel)
			u.moveTo(u.sel + 1)
		case "V":
			u.openMovePane()
		case key.NameReturn, key.NameEnter:
			u.openSelected()
		case "N":
			u.toggleRead()
		case "U":
			u.toggleUnreadOnly()
		case "!":
			u.toggleFlagged()
		case "C", key.NameLeftArrow:
			u.openPane()
		case "A":
			u.moveConversation(toArchive)
		case "S":
			u.moveConversation(toJunk)
		case "D", key.NameDeleteForward:
			u.moveConversation(toTrash)
		case "M":
			u.newMessage()
		case "R": // r replies to all, Shift+R to the sender only
			if ke.Modifiers.Contain(key.ModShift) {
				u.replyFromList(kindReply)
			} else {
				u.replyFromList(kindReplyAll)
			}
		case "G": // reply all's old key, kept for habit
			u.replyFromList(kindReplyAll)
		case "F":
			if ke.Modifiers.Contain(key.ModShift) {
				u.openFilters()
			} else {
				u.replyFromList(kindForward)
			}
		case "/":
			u.endSimilar()
			u.searching = true
			u.focusReq = &u.search
		case key.NameEscape:
			switch {
			case u.similar != nil:
				u.endSimilar()
				u.notice = ""
			case len(u.marks) > 0:
				u.clearMarks()
				u.notice = ""
			case u.searching:
				u.clearFilter()
			case u.onlyUnread:
				u.toggleUnreadOnly()
			}
		case "Q":
			if w := u.w.Load(); w != nil {
				w.Perform(system.ActionClose)
			}
		}
	}

	for {
		ev, ok := u.click.Update(gtx.Source)
		if !ok {
			break
		}
		switch ev.Kind {
		case gesture.KindPress:
			u.focusReq = u.listTag
			i := u.rowAt(ev.Position.Y)
			switch {
			case i < 0:
			case ev.Modifiers.Contain(key.ModShift):
				u.extendTo(i)
			case ev.Modifiers.Contain(key.ModCtrl):
				u.toggleMark(i)
				u.sel = i
			default:
				u.sel, u.anchor = i, -1
			}
		case gesture.KindClick:
			if ev.NumClicks >= 2 && u.rowAt(ev.Position.Y) == u.sel {
				u.openSelected()
			}
		}
	}

	if !u.searching {
		return
	}
	for {
		ev, ok := u.search.Update(gtx)
		if !ok {
			break
		}
		switch ev.(type) {
		case widget.ChangeEvent:
			keep := ""
			if c := u.current(); c != nil {
				keep = c.key
			}
			u.applyFilter(keep)
		case widget.SubmitEvent:
			u.focusReq = u.listTag
		}
	}
	for {
		ev, ok := gtx.Event(key.Filter{Focus: &u.search, Name: key.NameEscape},
			key.Filter{Focus: &u.search, Name: key.NameReturn, Required: key.ModCtrl},
			key.Filter{Focus: &u.search, Name: key.NameEnter, Required: key.ModCtrl})
		if !ok {
			break
		}
		if ke, ok := ev.(key.Event); ok && ke.State == key.Press {
			if ke.Name == key.NameEscape {
				u.clearFilter()
			} else {
				u.startServerSearch()
				return
			}
		}
	}
}

func (u *ui) clearFilter() {
	keep := ""
	if c := u.current(); c != nil {
		keep = c.key
	}
	u.search.SetText("")
	u.searching = false
	u.applyFilter(keep)
	u.focusReq = u.listTag
}

func (u *ui) layoutList(gtx layout.Context) layout.Dimensions {
	children := []layout.FlexChild{
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			d := u.header(gtx)
			u.listTop = d.Size.Y + gtx.Dp(1) // the divider below it
			return d
		}),
		layout.Rigid(u.divider),
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{}.Layout(gtx,
				layout.Rigid(u.layoutPane),
				layout.Flexed(1, u.listArea),
			)
		}),
	}
	if u.searching {
		children = append(children, layout.Rigid(u.divider), layout.Rigid(u.searchBar))
	}
	if u.pane.open && u.pane.naming {
		children = append(children, layout.Rigid(u.divider), layout.Rigid(u.nameBar))
	}
	hints := listHints
	switch {
	case u.pane.open && u.pane.naming:
		hints = "Enter creates the folder · Esc cancels"
	case u.pane.open && len(u.pane.moving) > 0:
		hints = "Move " + conversations(len(u.pane.moving)) + " to: j/k choose a folder · Enter or → moves · n new folder · Esc cancels"
	case u.pane.open:
		hints = "j/k preview a folder · Enter or → open and sync it · n new folder · d delete · Esc, c or ← back to " + u.pane.origin.Name + " · ? all keys"
	case u.showingResults():
		hints = resultHints
	case u.searching:
		hints = "Enter back to the list · Ctrl+Enter searches all folders on the server · Esc clears"
	case u.similar != nil:
		hints = fmt.Sprintf("Look-alikes of the junked mail, %d marked · s junks the marked · d trashes them · Space unmarks · Esc back to all", u.markCount())
	case u.markCount() > 0:
		hints = fmt.Sprintf("%d marked · a archive · s junk · d trash · v move to · N read/unread · ! flag · Space or Shift+j/k mark more · Esc clears", u.markCount())
	}
	children = append(children, layout.Rigid(u.statusBar(hints)))
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
}

func (u *ui) header(gtx layout.Context) layout.Dimensions {
	unreadCount := 0
	for _, e := range u.entries {
		if e.FolderID == u.folder.ID && unread(e.Summary) {
			unreadCount++
		}
	}
	parts := []string{u.account.Name, u.folder.Name}
	switch {
	case u.showingResults():
		parts = u.resultsHeader()
	case u.similar != nil:
		parts = append(parts, fmt.Sprintf("%d like “%s”", len(u.view), u.similar.subject))
	case u.searching && u.search.Len() > 0:
		parts = append(parts, fmt.Sprintf("%d of %d conversations match", len(u.view), len(u.convs)))
		if u.onlyUnread {
			parts = append(parts, "unread only")
		}
	case u.onlyUnread:
		parts = append(parts, fmt.Sprintf("%d unread of %d conversations", len(u.view), len(u.convs)))
	default:
		parts = append(parts, fmt.Sprintf("%d conversations", len(u.convs)), fmt.Sprintf("%d unread", unreadCount))
	}
	switch {
	case u.daemon == nil || u.down:
		parts = append(parts, "foonmaild not running: cached mail only")
	case u.status != nil && !u.status.Online:
		parts = append(parts, "offline")
	}
	return layout.Inset{Top: 10, Bottom: 10, Left: 12, Right: 12}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				l := material.Label(u.th, 16, strings.Join(parts, " · "))
				l.Font.Weight = font.Bold
				return l.Layout(gtx)
			}),
			layout.Rigid(u.accountLine),
		)
	})
}

// accountLine lists the accounts with their unread inbox mail, the shown
// one first in bold, when there is more than one.
func (u *ui) accountLine(gtx layout.Context) layout.Dimensions {
	if len(u.accounts) < 2 {
		return layout.Dimensions{}
	}
	var items []layout.FlexChild
	label := func(s string, c color.NRGBA, bold bool) {
		items = append(items, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			l := material.Label(u.th, u.th.TextSize*0.85, s)
			l.Color, l.MaxLines = c, 1
			if bold {
				l.Font.Weight = font.Bold
			}
			return l.Layout(gtx)
		}))
	}
	for i, a := range u.accounts {
		if i > 0 {
			label("  ·  ", u.muted, false)
		}
		current := a.id == u.accountID
		c := u.muted
		if current {
			c = u.th.Fg
		}
		label(a.cfg.Name, c, current)
		if n := u.inboxUnread[a.id]; n > 0 {
			label(" "+fmt.Sprint(n), u.accent, current)
		}
	}
	label("    Tab switches", u.muted, false)
	return layout.Inset{Top: 4}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Alignment: layout.Baseline}.Layout(gtx, items...)
	})
}

func (u *ui) listArea(gtx layout.Context) layout.Dimensions {
	size := gtx.Constraints.Max
	u.viewH = size.Y
	defer clip.Rect{Max: size}.Push(gtx.Ops).Pop()
	event.Op(gtx.Ops, u.listTag)
	u.click.Add(gtx.Ops)
	if len(u.view) == 0 {
		msg := "This folder is empty."
		if u.showingResults() {
			msg = "Nothing found yet."
			if !u.server.running {
				msg = "Nothing found on the server. / changes the search, Esc goes back."
			}
		} else if u.searching && u.search.Len() > 0 {
			msg = "No conversations match."
		} else if u.onlyUnread {
			msg = "No unread conversations. u shows them all."
		} else if u.folder.UIDValidity == 0 {
			msg = "This folder hasn't been synced yet."
		}
		layout.Center.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
			l := material.Label(u.th, u.th.TextSize, msg)
			l.Color = u.muted
			return l.Layout(gtx)
		})
		return layout.Dimensions{Size: size}
	}
	material.List(u.th, &u.list).Layout(gtx, len(u.view), u.row)
	return layout.Dimensions{Size: size}
}

func (u *ui) row(gtx layout.Context, i int) layout.Dimensions {
	c := &u.convs[u.view[i]]
	size := image.Pt(gtx.Constraints.Max.X, u.rowH)
	gtx.Constraints = layout.Exact(size)
	marked := u.marks[c.key]
	if marked {
		paint.FillShape(gtx.Ops, u.markBg, clip.Rect{Max: size}.Op())
	}
	// No selection shows while a filter is being typed, so Enter isn't
	// forgotten: the keys still go to the filter, not the list.
	if i == u.sel && !gtx.Focused(&u.search) {
		bg := u.selBgBlurred
		if gtx.Focused(u.listTag) {
			bg = u.selBg
		}
		paint.FillShape(gtx.Ops, bg, clip.Rect{Max: size}.Op())
	}
	var f font.Font
	if c.unread > 0 {
		f.Weight = font.Bold
	}
	flags := ""
	if marked {
		flags += "✓"
	}
	if c.unread > 0 {
		flags += "N"
	}
	if c.flagged {
		flags += "!"
	}
	count := ""
	if len(c.members) > 1 {
		count = fmt.Sprintf("%d", len(c.members))
	}
	subject := c.subject
	if strings.TrimSpace(subject) == "" {
		subject = "(no subject)"
	}
	results := u.showingResults()
	folder, inBody := layout.Widget(nil), ""
	if results {
		folder = u.cell(150, u.server.names[c.folder], font.Font{}, u.muted)
		if u.server.onlyInBody(c) {
			inBody = "in body"
		}
	}
	return layout.Inset{Left: 12, Right: 12}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		cols := []layout.FlexChild{
			layout.Rigid(u.cell(36, flags, font.Font{Weight: font.Bold}, u.accent)),
			layout.Rigid(u.cell(96, shortDate(c.latest, u.now()), font.Font{}, u.muted)),
		}
		if folder != nil {
			cols = append(cols, layout.Rigid(folder))
		}
		return layout.Flex{Alignment: layout.Middle}.Layout(gtx, append(cols,
			layout.Rigid(u.cell(230, c.people, f, u.th.Fg)),
			layout.Rigid(u.cell(36, count, font.Font{}, u.muted)),
			layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				l := material.Label(u.th, u.th.TextSize, subject)
				l.MaxLines, l.Font.Weight = 1, f.Weight
				return l.Layout(gtx)
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				if inBody == "" {
					return layout.Dimensions{}
				}
				l := material.Label(u.th, u.th.TextSize*0.85, inBody)
				l.Color, l.MaxLines = u.muted, 1
				return layout.Inset{Left: 8}.Layout(gtx, l.Layout)
			}),
		)...)
	})
}

func (u *ui) cell(widthDp unit.Dp, text string, f font.Font, c color.NRGBA) layout.Widget {
	return func(gtx layout.Context) layout.Dimensions {
		w := min(gtx.Dp(widthDp), gtx.Constraints.Max.X)
		gtx.Constraints.Min.X, gtx.Constraints.Max.X = w, w
		inner := gtx
		inner.Constraints.Max.X = max(0, w-gtx.Dp(8))
		inner.Constraints.Min.X = 0
		l := material.Label(u.th, u.th.TextSize, text)
		l.MaxLines, l.Font.Weight, l.Color = 1, f.Weight, c // keeps the theme face, with its emoji font
		d := l.Layout(inner)
		d.Size.X = w
		return d
	}
}

func (u *ui) searchBar(gtx layout.Context) layout.Dimensions {
	return layout.Inset{Top: 8, Bottom: 8, Left: 12, Right: 12}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Alignment: layout.Baseline}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				l := material.Label(u.th, u.th.TextSize, "Filter: ")
				l.Color = u.muted
				return l.Layout(gtx)
			}),
			layout.Flexed(1, material.Editor(u.th, &u.search, "sender, recipient or subject · Enter keeps it · Esc clears").Layout),
		)
	})
}

// Conversation view

func (u *ui) updateView(gtx layout.Context) {
	o := u.conv
	if o == nil {
		return
	}
	for {
		if u.mode != modeView || u.conv != o {
			return
		}
		ev, ok := gtx.Event(
			key.Filter{Name: key.NameEscape},
			key.Filter{Name: "Q"},
			key.Filter{Name: "I"},
			key.Filter{Name: "J"},
			key.Filter{Name: "K"},
			key.Filter{Name: "N"},
			key.Filter{Name: "!", Optional: key.ModShift},
			key.Filter{Name: "P"},
			key.Filter{Name: "H"},
			key.Filter{Name: "A"},
			key.Filter{Name: "S"},
			key.Filter{Name: "D"},
			key.Filter{Name: key.NameDeleteForward},
			key.Filter{Name: "M"},
			key.Filter{Name: "R", Optional: key.ModShift},
			key.Filter{Name: "G"},
			key.Filter{Name: "F", Optional: key.ModShift},
			key.Filter{Name: "?", Optional: key.ModShift},
			key.Filter{Name: "O"},
			key.Filter{Name: "W"},
			key.Filter{Name: "B"},
			key.Filter{Name: "V"},
			key.Filter{Name: key.NameSpace},
			key.Filter{Name: "-"},
			key.Filter{Name: key.NamePageDown},
			key.Filter{Name: key.NamePageUp},
			key.Filter{Name: key.NameDownArrow},
			key.Filter{Name: key.NameUpArrow},
			key.Filter{Name: key.NameLeftArrow},
			key.Filter{Name: key.NameRightArrow},
			key.Filter{Name: key.NameReturn},
			key.Filter{Name: key.NameEnter},
			key.Filter{Name: key.NameDeleteBackward},
			key.Filter{Name: "0"}, key.Filter{Name: "1"}, key.Filter{Name: "2"}, key.Filter{Name: "3"},
			key.Filter{Name: "4"}, key.Filter{Name: "5"}, key.Filter{Name: "6"}, key.Filter{Name: "7"},
			key.Filter{Name: "8"}, key.Filter{Name: "9"},
		)
		if !ok {
			break
		}
		ke, ok := ev.(key.Event)
		if !ok || ke.State != key.Press {
			continue
		}
		if ke.Name != "D" && ke.Name != key.NameDeleteForward {
			u.pendingDelete = ""
		}
		page := u.viewH * 9 / 10
		switch name := ke.Name; {
		case len(name) == 1 && name[0] >= '0' && name[0] <= '9':
			if len(o.linkInput) < 4 {
				o.linkInput += string(name)
			}
		case name == key.NameDeleteBackward && o.linkInput != "":
			o.linkInput = o.linkInput[:len(o.linkInput)-1]
		case (name == key.NameReturn || name == key.NameEnter) && o.linkInput != "":
			u.openLink(o)
		case name == key.NameEscape && o.linkInput != "":
			o.linkInput = ""
		case name == key.NameEscape || name == "Q" || name == "I":
			u.mode = modeList
			u.focusReq = u.listTag
		case name == "J" || name == key.NameRightArrow:
			if u.sel < len(u.view)-1 {
				u.moveTo(u.sel + 1)
				u.open()
			}
		case name == "K" || name == key.NameLeftArrow:
			if u.sel > 0 {
				u.moveTo(u.sel - 1)
				u.open()
			}
		case name == "N":
			o.cur = min(o.cur+1, len(o.parts)-1)
			o.list.Position = layout.Position{First: o.cur}
		case name == "P":
			// Back to the top of the current message first, if it is scrolled.
			if o.list.Position.First != o.cur || o.list.Position.Offset == 0 {
				o.cur = max(o.cur-1, 0)
			}
			o.list.Position = layout.Position{First: o.cur}
		case name == "H":
			o.showQuotes = !o.showQuotes
		case name == "!":
			u.toggleFlagged()
		case name == "A":
			u.moveConversation(toArchive)
		case name == "S":
			u.moveConversation(toJunk)
		case name == "D" || name == key.NameDeleteForward:
			u.moveConversation(toTrash)
		case name == "M":
			u.newMessage()
		case name == "R" && ke.Modifiers.Contain(key.ModShift):
			u.replyFromView(kindReply)
		case name == "R":
			u.replyFromView(kindReplyAll)
		case name == "O":
			u.attachment(o, false)
		case name == "W":
			u.attachment(o, true)
		case name == "B":
			u.openInBrowser(o)
		case name == "G": // reply all's old key, kept for habit
			u.replyFromView(kindReplyAll)
		case name == "V":
			u.openMovePane()
		case name == "?":
			u.openHelp()
		case name == "F" && ke.Modifiers.Contain(key.ModShift):
			u.openFilters()
		case name == "F":
			u.replyFromView(kindForward)
		case name == key.NameSpace || name == key.NamePageDown:
			u.scrollBody(page)
		case name == "-" || name == key.NamePageUp:
			u.scrollBody(-page)
		case name == key.NameDownArrow:
			u.arrowDown(o)
		case name == key.NameUpArrow:
			u.arrowUp(o)
		}
	}
}

// arrowDown scrolls the current message while more of it is below the
// view, stopping where it ends; from there it moves to the next message.
// A conversation of one message just scrolls.
func (u *ui) arrowDown(o *openConv) {
	step := 3 * u.rowH
	_, bottom, ok := o.curBounds()
	switch {
	case len(o.parts) < 2 || !ok:
		u.scrollBody(step)
	case bottom > u.viewH:
		u.scrollBody(min(step, bottom-u.viewH))
	case o.cur < len(o.parts)-1:
		o.cur++
		o.list.Position = layout.Position{First: o.cur}
	}
}

// arrowUp scrolls back to the top of the current message, then moves to
// the previous one, showing its end if it doesn't fit in the view.
func (u *ui) arrowUp(o *openConv) {
	step := 3 * u.rowH
	top, _, ok := o.curBounds()
	switch {
	case len(o.parts) < 2 || !ok:
		u.scrollBody(-step)
	case top < 0:
		u.scrollBody(max(-step, top))
	case o.cur > 0:
		o.cur--
		pos := layout.Position{First: o.cur}
		if h, known := o.heights[o.cur]; known && h > u.viewH {
			pos.Offset = h - u.viewH
		}
		o.list.Position = pos
	}
}

// curBounds is where the current message's top and bottom are in the
// view, from the heights drawn last frame.
func (o *openConv) curBounds() (top, bottom int, ok bool) {
	pos := o.list.Position
	if o.cur < pos.First {
		return 0, 0, false
	}
	top = -pos.Offset
	for i := pos.First; i < o.cur; i++ {
		h, known := o.heights[i]
		if !known {
			return 0, 0, false
		}
		top += h
	}
	h, known := o.heights[o.cur]
	return top, top + h, known
}

func (u *ui) scrollBody(px int) {
	if u.conv != nil {
		// The list carries an offset past the first item over to the next
		// items, and a negative one back to earlier items.
		u.conv.list.Position.Offset += px
	}
}

func (u *ui) layoutView(gtx layout.Context) layout.Dimensions {
	o := u.conv
	if o == nil {
		u.mode = modeList
		return layout.Dimensions{}
	}
	hints := viewHints
	if o.linkInput != "" {
		hints = fmt.Sprintf("%s: Enter opens link [%s] · o opens attachment #%s · w saves it · Esc cancels", o.linkInput, o.linkInput, o.linkInput)
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(u.convHeader),
		layout.Rigid(u.divider),
		layout.Flexed(1, u.convBody),
		layout.Rigid(u.statusBar(hints)),
	)
}

func (u *ui) convHeader(gtx layout.Context) layout.Dimensions {
	o := u.conv
	subject := o.conv.subject
	if strings.TrimSpace(subject) == "" {
		subject = "(no subject)"
	}
	info := o.conv.people
	if n := len(o.parts) - o.rebuilt; n > 1 {
		info = fmt.Sprintf("%d messages · %s", n, info)
	}
	if o.rebuilt > 0 {
		info += fmt.Sprintf(" · %d rebuilt from quotes", o.rebuilt)
	}
	return layout.Inset{Top: 12, Bottom: 12, Left: 16, Right: 16}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				l := material.Label(u.th, 18, subject)
				l.Font.Weight = font.Bold
				return layout.Inset{Bottom: 4}.Layout(gtx, l.Layout)
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				l := material.Label(u.th, u.th.TextSize, info)
				l.Color = u.muted
				return l.Layout(gtx)
			}),
		)
	})
}

func (u *ui) convBody(gtx layout.Context) layout.Dimensions {
	o := u.conv
	u.viewH = gtx.Constraints.Max.Y
	// Watch the mouse button without taking events from the text (see
	// releaseTextFocus).
	defer clip.Rect{Max: gtx.Constraints.Max}.Push(gtx.Ops).Pop()
	defer pointer.PassOp{}.Push(gtx.Ops).Pop()
	event.Op(gtx.Ops, u.viewPtr)
	width := max(40, gtx.Constraints.Max.X/max(1, gtx.Sp(u.th.TextSize)*6/10))
	dims := material.List(u.th, &o.list).Layout(gtx, len(o.parts), func(gtx layout.Context, i int) layout.Dimensions {
		inset := layout.Inset{Top: 8, Bottom: 8, Left: 16, Right: 16}
		p := o.parts[i]
		current := i == o.cur && len(o.parts) > 1
		if !current && !p.unread && p.rebuilt == nil {
			d := inset.Layout(gtx, u.partWidget(o, p, i, width))
			o.heights[i] = d.Size.Y
			return d
		}
		m := op.Record(gtx.Ops)
		d := inset.Layout(gtx, u.partWidget(o, p, i, width))
		call := m.Stop()
		o.heights[i] = d.Size.Y
		top := gtx.Dp(inset.Top)
		if i > 0 {
			top += gtx.Dp(1) // below the divider
		}
		if p.unread {
			// A message that was new when the conversation opened is tinted,
			// so what arrived since last time stands out even once it is read.
			bg := image.Rect(0, top, d.Size.X, d.Size.Y)
			paint.FillShape(gtx.Ops, u.newBg, clip.Rect(bg).Op())
		}
		bottom := d.Size.Y - gtx.Dp(inset.Bottom)
		switch {
		case p.rebuilt != nil:
			// A message rebuilt from a quote gets a dashed bar, in the
			// accent color when it is the current one.
			c := u.muted
			if current {
				c = u.accent
			}
			dash, gap := gtx.Dp(6), gtx.Dp(4)
			for y := top; y < bottom; y += dash + gap {
				seg := image.Rect(gtx.Dp(5), y, gtx.Dp(8), min(y+dash, bottom))
				paint.FillShape(gtx.Ops, c, clip.UniformRRect(seg, gtx.Dp(1)).Op(gtx.Ops))
			}
		case current:
			// The current message gets a bar down its left side.
			bar := image.Rect(gtx.Dp(5), top, gtx.Dp(8), bottom)
			paint.FillShape(gtx.Ops, u.accent, clip.UniformRRect(bar, gtx.Dp(1)).Op(gtx.Ops))
		}
		call.Add(gtx.Ops)
		return d
	})
	// Scrolled out of sight, the current message becomes the top one shown.
	if pos := o.list.Position; o.cur < pos.First || o.cur >= pos.First+pos.Count {
		o.cur = pos.First
	}
	return dims
}

// partWidget draws one message of a conversation: who and when, the body,
// then its links and attachments.
func (u *ui) partWidget(o *openConv, p *part, i, width int) layout.Widget {
	if p.rebuilt != nil {
		return u.rebuiltWidget(o, p, i)
	}
	return func(gtx layout.Context) layout.Dimensions {
		e := p.entry
		who, addr := senderName(e.From), ""
		if r := p.rendered; r != nil && len(r.From) > 0 {
			who, addr = displayName(r.From[0]), r.From[0].Addr
			if who == addr {
				addr = ""
			}
		}
		nameColor := u.th.Fg
		if i == o.cur && len(o.parts) > 1 {
			nameColor = u.accent
		}
		meta := e.Date.Local().Format("Mon, 2 Jan 2006 15:04")
		sent := e.FolderID != u.folder.ID
		var rows []layout.FlexChild
		if i > 0 {
			rows = append(rows, layout.Rigid(u.divider))
		}
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Inset{Top: 8, Bottom: 8}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Alignment: layout.Baseline}.Layout(gtx,
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								if !p.unread {
									return layout.Dimensions{}
								}
								l := material.Label(u.th, u.th.TextSize, "● ")
								l.Color = u.accent
								return l.Layout(gtx)
							}),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Label(u.th, u.th.TextSize, who)
								l.Font.Weight, l.MaxLines, l.Color = font.Bold, 1, nameColor
								return l.Layout(gtx)
							}),
							layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
								if addr == "" {
									return layout.Dimensions{Size: image.Pt(gtx.Constraints.Min.X, 0)}
								}
								l := material.Label(u.th, u.th.TextSize*0.9, "  "+addr)
								l.Color, l.MaxLines = u.muted, 1
								return l.Layout(gtx)
							}),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								what := ""
								switch {
								case sent:
									what = "sent · "
								case p.unread:
									what = "new · "
								default:
									return layout.Dimensions{}
								}
								l := material.Label(u.th, u.th.TextSize*0.9, what)
								l.Color = u.accent
								return l.Layout(gtx)
							}),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Label(u.th, u.th.TextSize*0.9, meta)
								l.Color = u.muted
								return l.Layout(gtx)
							}),
						)
					}),
					layout.Rigid(u.recipients(p.rendered)),
				)
			})
		}))
		note := func(s string) layout.FlexChild {
			return layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				l := material.Label(u.th, u.th.TextSize, s)
				l.Color = u.muted
				return l.Layout(gtx)
			})
		}
		switch {
		case p.loading:
			rows = append(rows, note("Loading…"))
		case p.err != nil:
			rows = append(rows, note("Couldn't show this message: "+p.err.Error()))
		default:
			r := p.rendered
			text, spans := bodyView(r, o.showQuotes)
			if r.Source == render.SourceNone {
				text, spans = "(This message has no text.)", nil
			}
			colors := u.spanColors(spans)
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return u.coloredText(gtx, &p.body, u.mono, u.th.TextSize, text, colors)
			}))
			if r.Source == render.SourceHTML {
				rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Inset{Top: 6}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						l := material.Label(u.th, u.th.TextSize*0.85, "Converted from HTML.")
						l.Color = u.muted
						return l.Layout(gtx)
					})
				}))
			}
			shown, hidden := shownLinks(r, text, spans)
			if links := linkLines(shown, width); len(links) > 0 {
				rows = append(rows, layout.Rigid(u.section("Links", links, true)))
			}
			if hidden > 0 {
				what := fmt.Sprintf("%d more links in the folded text · h shows them", hidden)
				if hidden == 1 {
					what = "1 more link in the folded text · h shows it"
				}
				rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					l := material.Label(u.th, u.th.TextSize*0.85, what)
					l.Color = u.muted
					return layout.Inset{Top: 2}.Layout(gtx, l.Layout)
				}))
			}
			if atts := attachmentLines(r); len(atts) > 0 {
				rows = append(rows, layout.Rigid(u.section("Attachments", atts, true)))
			}
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	}
}

// section lists lines under a title; numbered lines start with their
// number ("[N]" or "#N") and a space, and the number is colored like the
// links in the text.
func (u *ui) section(title string, lines []string, numbered bool) layout.Widget {
	return func(gtx layout.Context) layout.Dimensions {
		children := []layout.FlexChild{
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				l := material.Label(u.th, u.th.TextSize*0.9, title)
				l.Color, l.Font.Weight = u.muted, font.Bold
				return layout.Inset{Top: 10, Bottom: 4}.Layout(gtx, l.Layout)
			}),
		}
		for _, line := range lines {
			num := ""
			if numbered {
				num, line = splitNumber(line)
			}
			children = append(children, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						l := material.Label(u.th, u.th.TextSize*0.9, num)
						l.Font, l.Color = u.mono, u.accent
						return l.Layout(gtx)
					}),
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
						l := material.Label(u.th, u.th.TextSize*0.9, line)
						l.MaxLines, l.Font = 1, u.mono
						return l.Layout(gtx)
					}))
			}))
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
	}
}

// Shared

func (u *ui) divider(gtx layout.Context) layout.Dimensions {
	size := image.Pt(gtx.Constraints.Max.X, gtx.Dp(1))
	paint.FillShape(gtx.Ops, u.line, clip.Rect{Max: size}.Op())
	return layout.Dimensions{Size: size}
}

func (u *ui) statusBar(hints string) layout.Widget {
	return func(gtx layout.Context) layout.Dimensions {
		macro := op.Record(gtx.Ops)
		dims := layout.Inset{Top: 8, Bottom: 8, Left: 12, Right: 12}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
			gtx.Constraints.Min.X = gtx.Constraints.Max.X
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					if u.notice == "" {
						return layout.Dimensions{}
					}
					return layout.Inset{Bottom: 4}.Layout(gtx, material.Label(u.th, u.th.TextSize*0.9, u.notice).Layout)
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					l := material.Label(u.th, u.th.TextSize*0.8, hints)
					l.Color = u.muted
					return l.Layout(gtx)
				}),
			)
		})
		call := macro.Stop()
		paint.FillShape(gtx.Ops, u.barBg, clip.Rect{Max: dims.Size}.Op())
		call.Add(gtx.Ops)
		return dims
	}
}

// recipients is the "to … cc …" line under a message's sender.
func (u *ui) recipients(r *render.Message) layout.Widget {
	return func(gtx layout.Context) layout.Dimensions {
		if r == nil || len(r.To)+len(r.Cc) == 0 {
			return layout.Dimensions{}
		}
		var parts []layout.FlexChild
		field := func(label string, as []render.Address) {
			if len(as) == 0 {
				return
			}
			names := make([]string, len(as))
			for i, a := range as {
				names[i] = displayName(a)
			}
			prefix := label + " "
			if len(parts) > 0 {
				prefix = "   " + prefix
			}
			parts = append(parts,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					l := material.Label(u.th, u.th.TextSize*0.85, prefix)
					l.Color = u.muted
					return l.Layout(gtx)
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					l := material.Label(u.th, u.th.TextSize*0.85, strings.Join(names, ", "))
					l.MaxLines = 1
					return l.Layout(gtx)
				}))
		}
		field("to", r.To)
		field("cc", r.Cc)
		return layout.Inset{Top: 2}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Alignment: layout.Baseline}.Layout(gtx, parts...)
		})
	}
}

// spanColors gives the shown text's spans their theme colors.
func (u *ui) spanColors(spans []textSpan) []colorSpan {
	out := make([]colorSpan, 0, len(spans))
	for _, s := range spans {
		c := u.muted
		switch s.kind {
		case spanLink:
			c = u.accent
		case spanQuote:
			if len(u.quoteColors) > 0 {
				c = u.quoteColors[(s.depth-1)%len(u.quoteColors)]
			}
		}
		out = append(out, colorSpan{start: s.start, end: s.end, color: c})
	}
	return out
}

// rebuiltWidget draws a message rebuilt from a quote: muted, with the
// time as the quote wrote it, and a line saying it isn't a real message.
func (u *ui) rebuiltWidget(o *openConv, p *part, i int) layout.Widget {
	return func(gtx layout.Context) layout.Dimensions {
		r := p.rebuilt
		nameColor := u.muted
		if i == o.cur {
			nameColor = u.accent
		}
		when := r.When
		if !r.Date.IsZero() {
			when = r.Date.Format("Mon, 2 Jan 2006 15:04")
		}
		addr := ""
		if r.Addr != "" && r.Addr != r.Who {
			addr = "  " + r.Addr
		}
		small := func(s string, c color.NRGBA) layout.Widget {
			return func(gtx layout.Context) layout.Dimensions {
				l := material.Label(u.th, u.th.TextSize*0.9, s)
				l.Color, l.MaxLines = c, 1
				return l.Layout(gtx)
			}
		}
		var rows []layout.FlexChild
		if i > 0 {
			rows = append(rows, layout.Rigid(u.divider))
		}
		rows = append(rows,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Top: 8, Bottom: 8}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return layout.Flex{Alignment: layout.Baseline}.Layout(gtx,
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									l := material.Label(u.th, u.th.TextSize, r.Who)
									l.Font.Weight, l.MaxLines, l.Color = font.Bold, 1, nameColor
									return l.Layout(gtx)
								}),
								layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
									if addr == "" {
										return layout.Dimensions{Size: image.Pt(gtx.Constraints.Min.X, 0)}
									}
									return small(addr, u.muted)(gtx)
								}),
								layout.Rigid(small("rebuilt · ", u.muted)),
								layout.Rigid(small(when, u.muted)),
							)
						}),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							s := "Not a real message: read back from the quote in " + senderName(p.source.entry.From) + "'s reply below"
							l := material.Label(u.th, u.th.TextSize*0.85, s)
							l.Color, l.Font.Style = u.muted, font.Italic
							return layout.Inset{Top: 2}.Layout(gtx, l.Layout)
						}),
					)
				})
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				text := r.Text
				if strings.TrimSpace(text) == "" {
					text = "(The quote has no text.)"
				}
				if !o.showQuotes {
					text, _ = foldSignatures(text, nil)
				}
				return u.coloredText(gtx, &p.body, u.mono, u.th.TextSize, text, []colorSpan{{0, len(text), u.muted}})
			}),
		)
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	}
}
