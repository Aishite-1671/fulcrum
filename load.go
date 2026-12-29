package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	quiet = 60 * time.Millisecond   // no network activity for this long
	gap   = 40 * time.Millisecond   // between two looks that must agree
	stale = 3 * time.Second         // longest wait for an unanswered request
	idle  = time.Second             // longest pause inside an answer of unknown length
	churn = 1500 * time.Millisecond // longest wait for a page that keeps changing
)

// Requests that can still change the text.
var matters = map[string]bool{"Document": true, "Script": true, "XHR": true, "Fetch": true, "Stylesheet": true}
var browserPath = regexp.MustCompile(`/devtools/browser/[A-Za-z0-9-]+$`)

type page struct {
	index                                               int
	url, target, session                                string
	started, lastNet, firstProbe, nextProbe             time.Time
	status                                              int
	visit                                               int                  // counts documents, so an answer about a page already left is not used for the next one
	open                                                map[string]time.Time // request -> when to stop waiting for it
	body                                                map[string]int       // answered request -> bytes still to come, -1 unknown
	arrived, probing, extracting, done, peeked, partial bool
	seen, err, note                                     string
	out                                                 obj
	ms                                                  int64
}

type loader struct {
	c         *cdp
	pages     []*page
	bySession map[string]*page
	active    []*page
	creating  int
	trouble   error
	finished  func(*page)
}

func (l *loader) try(err error) {
	if err != nil && l.trouble == nil {
		l.trouble = err
	}
}

func jsString(s string) string { b, _ := json.Marshal(s); return string(b) }

// extractJS yields {t: text, n: full length, title, url}, or {none: true} when --select matches nothing.
func extractJS() string {
	src := "const t=document.body?.innerText??document.documentElement?.textContent??''"
	if selectCSS != "" {
		src = "const e=[...document.querySelectorAll(" + jsString(selectCSS) + ")];if(!e.length)return{none:true,title:document.title,url:location.href};const t=e.map(x=>x.innerText??x.textContent).join('\\n')"
	}
	return "(()=>{" + src + ";return{t:t.slice(0," + strconv.Itoa(maxChars) + ").toWellFormed(),n:t.length,title:document.title.toWellFormed(),url:location.href}})()"
}

// load reads the pages in background tabs. Whatever happens, it closes the tabs it opened, and no others.
func load(pages []*page, finished func(*page)) error {
	var v obj
	if err := getJSON("/json/version", &v); err != nil {
		return err
	}
	path := browserPath.FindString(text(v["webSocketDebuggerUrl"])) // only the path is used, never the host
	if path == "" {
		return fmt.Errorf("port %d is not a debug Chrome", port)
	}
	conn, err := connect(path)
	if err != nil {
		return err
	}
	defer conn.close()
	l := &loader{c: newCDP(conn), pages: pages, bySession: map[string]*page{}, finished: finished}
	l.c.onEvent = l.event
	mustCleanUp.Store(true)
	defer l.cleanUp()

	queue := pages
	for len(queue) > 0 || len(l.active) > 0 {
		for len(l.active) < parallel && len(queue) > 0 {
			l.start(queue[0])
			queue = queue[1:]
		}
		wake := deadline
		for _, p := range append([]*page(nil), l.active...) {
			if t := l.tick(p); !t.IsZero() && t.Before(wake) {
				wake = t
			}
		}
		if l.trouble != nil {
			return l.trouble
		}
		if len(l.active) == 0 {
			continue
		}
		if ok, err := l.c.step(wake); err != nil {
			return err
		} else if !ok && !time.Now().Before(deadline) {
			break
		}
	}
	if l.trouble != nil {
		return l.trouble
	}
	// Out of time: take whatever is there, flagged as partial.
	grace := time.Now().Add(700 * time.Millisecond)
	for _, p := range append([]*page(nil), l.active...) {
		if p.arrived && !p.extracting {
			p.partial, p.note = true, "timed out, partial text"
			if waitFor != "" {
				p.note = "timed out before '" + waitFor + "' appeared, partial text"
			}
			l.extract(p)
		}
	}
	for l.extracting() {
		if ok, err := l.c.step(grace); err != nil {
			return err
		} else if !ok {
			break
		}
	}
	for _, p := range append([]*page(nil), l.active...) {
		l.finish(p, "timed out")
	}
	for _, p := range queue {
		p.done, p.err = true, "timed out before it started"
		finished(p)
	}
	return nil
}

func (l *loader) extracting() bool {
	for _, p := range l.active {
		if p.extracting {
			return true
		}
	}
	return false
}

// cleanUp closes our tabs and waits for Chrome to confirm.
func (l *loader) cleanUp() {
	l.c.ignoreInterrupt = true
	end := time.Now().Add(2 * time.Second)
	wait := func(more func() bool) {
		for more() {
			if ok, err := l.c.step(end); !ok || err != nil {
				return
			}
		}
	}
	wait(func() bool { return l.creating > 0 })
	left := 0
	for _, p := range l.pages {
		if p.target != "" {
			left++
			l.c.send("Target.closeTarget", obj{"targetId": p.target}, "", func(obj, string) { left-- })
			p.target = ""
		}
	}
	wait(func() bool { return left > 0 })
	if left += l.creating; left > 0 {
		warn(fmt.Sprintf("fulcrum: %d tab(s) may still be open, check `fulcrum ls`", left))
	}
}

func (l *loader) finish(p *page, e string) {
	if p.done {
		return
	}
	p.done, p.err, p.ms = true, e, time.Since(p.started).Milliseconds()
	for i, q := range l.active {
		if q == p {
			l.active = append(l.active[:i:i], l.active[i+1:]...)
			break
		}
	}
	delete(l.bySession, p.session)
	if p.target != "" {
		l.try(l.c.send("Target.closeTarget", obj{"targetId": p.target}, "", func(obj, string) { p.target = "" }))
	}
	l.finished(p)
}

func or(s, fallback string) string {
	if s != "" {
		return s
	}
	return fallback
}

func (l *loader) start(p *page) {
	p.started = time.Now()
	p.open, p.body = map[string]time.Time{}, map[string]int{}
	l.active = append(l.active, p)
	l.creating++
	l.try(l.c.send("Target.createTarget", obj{"url": "about:blank", "background": true}, "", func(r obj, e string) {
		l.creating--
		if p.target = text(r["targetId"]); p.target == "" {
			l.finish(p, or(e, "could not open a tab"))
			return
		}
		l.try(l.c.send("Target.attachToTarget", obj{"targetId": p.target, "flatten": true}, "", func(r obj, e string) {
			if p.session = text(r["sessionId"]); p.session == "" {
				l.finish(p, or(e, "could not attach"))
				return
			}
			l.bySession[p.session] = p
			l.navigate(p)
		}))
	}))
}

func (l *loader) navigate(p *page) {
	patterns := []obj{{"resourceType": "Document", "requestStage": "Response"}}
	if lite {
		for _, t := range []string{"Image", "Font", "Media"} {
			patterns = append(patterns, obj{"resourceType": t, "requestStage": "Request"})
		}
	}
	l.try(l.c.send("Page.enable", nil, p.session, nil))
	l.try(l.c.send("Network.enable", nil, p.session, nil))
	l.try(l.c.send("Network.setBypassServiceWorker", obj{"bypass": true}, p.session, nil)) // every document passes the check in paused
	l.try(l.c.send("Fetch.enable", obj{"patterns": patterns}, p.session, nil))
	// The page behaves as if visible. Navigate only once this is confirmed: sent together, the two crash the page
	// in about half of all loads (seen with Chrome 159).
	l.try(l.c.send("Emulation.setFocusEmulationEnabled", obj{"enabled": true}, p.session, func(_ obj, e string) {
		if e != "" {
			l.finish(p, e)
			return
		}
		l.try(l.c.send("Page.navigate", obj{"url": p.url}, p.session, func(r obj, e string) {
			if e = or(e, text(r["errorText"])); e != "" {
				l.finish(p, or(p.err, e))
				return
			}
			p.arrived, p.lastNet = true, time.Now()
		}))
	}))
}

func (l *loader) extract(p *page) {
	p.extracting = true
	visit := p.visit
	l.try(l.c.isolated(p.target, p.session, extractJS(), func(r obj, e string) {
		if p.done {
			return
		}
		if e != "" || (p.visit != visit && !p.partial) { // the page navigated away, try again
			p.extracting, p.seen, p.nextProbe = false, "", time.Now().Add(gap)
			return
		}
		if x := exception(r); x != "" {
			l.finish(p, x)
			return
		}
		p.out = sub(sub(r["result"])["value"])
		if p.out["none"] != nil {
			l.finish(p, "nothing matches --select")
			return
		}
		l.finish(p, "")
	}))
}

func (l *loader) event(method string, a obj, session string) {
	p := l.bySession[session]
	if p == nil {
		return
	}
	id, main, now := text(a["requestId"]), text(a["frameId"]) == p.target, time.Now()
	_, waiting := p.open[id]
	switch method {
	case "Network.requestWillBeSent":
		if matters[text(a["type"])] {
			p.open[id], p.lastNet = now.Add(stale), now
			delete(p.body, id)
		}
	case "Network.responseReceived":
		r := sub(a["response"])
		if main && text(a["type"]) == "Document" {
			p.status, _ = num(r["status"])
		}
		if !waiting {
			return
		}
		if text(r["mimeType"]) == "text/event-stream" { // never finishes, so don't wait
			delete(p.open, id)
			return
		}
		// Chrome never reports a response as finished when the page ignores its body, so count the bytes too.
		size, packed := -1, false
		for k, v := range sub(r["headers"]) {
			switch strings.ToLower(k) {
			case "content-length":
				if n, err := strconv.Atoi(text(v)); err == nil && n >= 0 {
					size = n
				}
			case "content-encoding":
				packed = true
			}
		}
		if packed {
			size = -1
		}
		p.body[id], p.open[id], p.lastNet = size, now.Add(idle), now
		if size == 0 {
			delete(p.open, id)
		}
	case "Network.dataReceived":
		left, answered := p.body[id]
		if !waiting || !answered {
			return
		}
		p.open[id], p.lastNet = now.Add(idle), now
		if left > 0 {
			n, _ := num(a["dataLength"])
			if left -= max(n, 0); left <= 0 {
				delete(p.open, id)
			}
			p.body[id] = left
		}
	case "Network.loadingFinished", "Network.loadingFailed":
		if waiting {
			delete(p.open, id)
			p.lastNet = now
		}
	case "Page.frameNavigated":
		if f, ok := a["frame"].(obj); ok && f["parentId"] == nil {
			// Requests of the page just left may never be reported as finished. Keep only the new document's own.
			for old := range p.open {
				if old != text(f["loaderId"]) {
					delete(p.open, old)
				}
			}
			p.seen, p.firstProbe, p.peeked, p.lastNet = "", time.Time{}, false, now
			p.visit++
		}
	case "Page.javascriptDialogOpening":
		l.try(l.c.send("Page.handleJavaScriptDialog", obj{"accept": false}, session, nil))
	case "Inspector.targetCrashed":
		l.finish(p, "the page crashed")
	case "Fetch.requestPaused":
		l.paused(p, id, main, a)
	}
}

// paused decides what happens to a document that has just arrived (and, with --lite, to an image request).
func (l *loader) paused(p *page, id string, main bool, a obj) {
	fail := func(reason string) {
		l.try(l.c.send("Fetch.failRequest", obj{"requestId": id, "errorReason": reason}, p.session, nil))
	}
	if text(a["resourceType"]) != "Document" {
		fail("BlockedByClient")
		return
	}
	code, answered := num(a["responseStatusCode"])
	list, _ := a["responseHeaders"].([]any)
	if !answered || (code >= 300 && code < 400) {
		l.try(l.c.send("Fetch.continueRequest", obj{"requestId": id}, p.session, nil))
		return
	}
	h, keep := map[string]string{}, []any{}
	for _, x := range list {
		name := strings.ToLower(text(sub(x)["name"]))
		h[name] = strings.ToLower(text(sub(x)["value"]))
		if name != "" && name != "content-encoding" && name != "content-length" && name != "transfer-encoding" { // the body arrives unpacked
			keep = append(keep, x)
		}
	}
	mime, _, _ := strings.Cut(h["content-type"], ";")
	mime = strings.TrimSpace(mime)
	refuse := ""
	if strings.HasPrefix(h["content-disposition"], "attachment") {
		refuse = "this address is a file download, not a page"
	} else if mime != "" && !strings.HasPrefix(mime, "text/") && !strings.HasSuffix(mime, "json") && !strings.HasSuffix(mime, "xml") && mime != "application/javascript" {
		refuse = "not a text page (" + mime + ")"
	}
	if refuse != "" {
		if main {
			p.err = refuse
		}
		fail("Aborted")
		return
	}
	// Pages can start downloads from script. Chrome's download setting would hit every tab, so instead this document
	// is handed over with a sandbox rule that lacks allow-downloads (test/dl-options.mjs). It also stops popups and
	// dialogs. Frames inside the page inherit it.
	l.try(l.c.send("Fetch.getResponseBody", obj{"requestId": id}, p.session, func(r obj, e string) {
		if p.done {
			return
		}
		body, ok := str(r["body"])
		if !ok {
			if main {
				l.finish(p, "could not read the page: "+or(e, "no body"))
			}
			return
		}
		if r["base64Encoded"] != true {
			body = base64.StdEncoding.EncodeToString([]byte(body))
		}
		rule := obj{"name": "Content-Security-Policy", "value": "sandbox allow-scripts allow-same-origin allow-forms"}
		l.try(l.c.send("Fetch.fulfillRequest", obj{"requestId": id, "responseCode": code, "responseHeaders": append(keep, rule), "body": body}, p.session, func(_ obj, e string) {
			if e != "" && main {
				l.finish(p, "could not protect the page: "+e)
			}
		}))
	}))
}

// tick checks whether a page is ready. It returns when to look again, or zero when an answer is on its way.
func (l *loader) tick(p *page) time.Time {
	if p.done || !p.arrived || p.probing || p.extracting {
		return time.Time{}
	}
	now := time.Now()
	if waitFor == "" { // with --wait-for the selector alone decides
		var first time.Time
		for _, t := range p.open {
			if t.After(now) && (first.IsZero() || t.Before(first)) {
				first = t
			}
		}
		if !first.IsZero() {
			return first
		}
		// One early look: a page without scripts cannot change once loaded, so it needs no settling time.
		if t := p.lastNet.Add(quiet); now.Before(t) && p.peeked {
			return t
		}
	}
	if now.Before(p.nextProbe) {
		return p.nextProbe
	}
	p.peeked, p.probing = true, true
	if p.firstProbe.IsZero() {
		p.firstProbe = now
	}
	have := "true"
	if waitFor != "" {
		have = "!!document.querySelector(" + jsString(waitFor) + ")"
	}
	before, visit := p.lastNet, p.visit
	l.try(l.c.isolated(p.target, p.session, "[document.readyState!=='loading'&&"+have+",document.getElementsByTagName('*').length+':'+(document.body?.textContent.length??0),document.scripts.length===0&&!document.querySelector('[onload],[onerror],meta[http-equiv=refresh i]')]", func(r obj, e string) {
		p.probing, p.nextProbe = false, time.Now().Add(gap)
		if p.done || e != "" || p.visit != visit {
			return
		}
		if x := exception(r); x != "" {
			l.finish(p, x)
			return
		}
		v, _ := sub(r["result"])["value"].([]any)
		if len(v) != 3 {
			return
		}
		ready, _ := v[0].(bool)
		print := text(v[1])
		plain, _ := v[2].(bool)
		same := print == p.seen && (waitFor != "" || p.lastNet.Equal(before))
		p.seen = print
		switch {
		case !ready:
			p.firstProbe = time.Time{}
		case waitFor == "" && plain && len(p.open) == 0:
			l.extract(p)
		case same:
			if waitFor == "" && len(p.open) > 0 {
				p.partial, p.note = true, fmt.Sprintf("%d request(s) still open, text may be incomplete", len(p.open))
			}
			l.extract(p)
		case time.Since(p.firstProbe) > churn:
			p.partial, p.note = true, "page keeps changing, this is a snapshot"
			l.extract(p)
		}
	}))
	return time.Time{}
}
