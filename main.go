// Fulcrum reads the text of web pages through a Chrome with a debug port. One binary, no background process, no
// dependencies. It talks to 127.0.0.1 only, closes every tab it opened and never closes any other.
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const usage = `usage: fulcrum [options] ls
       fulcrum [options] read <url | tab>...    text of pages; URLs load in parallel background tabs, then close
       fulcrum [options] js <tab> <script>      run script in an open tab, print the result;
                                                a script of - is read from standard input
  <tab>: id prefix (4+ characters) or ~text found in the tab's title or address
  --port N        debug port (default 9222)
  --timeout MS    whole-command limit (default 15000)
  --wait-for CSS  URL reads: wait until this selector exists
  --select CSS    only the text of matching elements
  --lite          URL reads: skip images, fonts and media
  --max N         characters per page (default 200000)
  --parallel N    tabs at once (default 6)
  --json          machine-readable output
exit: 0 ok, 1 failed, 2 bad usage, 3 text may be incomplete (the note says why)`

var (
	port, maxChars, parallel = 9222, 200_000, 6
	lite, asJSON             bool
	waitFor, selectCSS       string
	deadline                 time.Time
	interrupted              = make(chan struct{})
	mustCleanUp              atomic.Bool // tabs may be open, so an interrupt must not end the program at once
)

// clean drops terminal escapes, text-direction overrides and invisible tag characters that page text can carry.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if (r < 32 && r != 9 && r != 10) || (r >= 127 && r < 160) || (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069) || (r >= 0xE0000 && r <= 0xE007F) {
			return -1
		}
		return r
	}, s)
}
func oneLine(s string) string { return strings.NewReplacer("\n", " ", "\t", " ").Replace(clean(s)) }
func first(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
func warn(s string) { fmt.Fprintln(os.Stderr, clean(s)) }
func bad(s string)  { warn("fulcrum: " + s); os.Exit(2) }
func encode(v any) string {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	e.Encode(v)
	return clean(strings.TrimSuffix(b.String(), "\n"))
}

func parse(in []string) (args []string) {
	value := func(name string) string {
		if len(in) == 0 {
			bad(name + " needs a value")
		}
		v := in[0]
		in = in[1:]
		return v
	}
	number := func(name string, lo, hi int) int {
		v, err := strconv.Atoi(value(name))
		if err != nil || v < lo || v > hi {
			bad(fmt.Sprintf("%s must be %d to %d", name, lo, hi))
		}
		return v
	}
	timeout, options := 15000, true
	for len(in) > 0 {
		a := in[0]
		in = in[1:]
		if !options || !strings.HasPrefix(a, "--") || (len(args) >= 2 && args[0] == "js") {
			args = append(args, a)
			continue
		}
		switch a {
		case "--":
			options = false
		case "--port":
			port = number(a, 1024, 65535)
		case "--timeout":
			timeout = number(a, 100, 300000)
		case "--max":
			maxChars = number(a, 1, 20_000_000)
		case "--parallel":
			parallel = number(a, 1, 16)
		case "--wait-for":
			waitFor = value(a)
		case "--select":
			selectCSS = value(a)
		case "--lite":
			lite = true
		case "--json":
			asJSON = true
		case "--help":
			fmt.Println(usage)
			os.Exit(0)
		default:
			bad("unknown option " + a)
		}
	}
	deadline = time.Now().Add(time.Duration(timeout) * time.Millisecond)
	return args
}

type tab struct{ id, title, url string }

var tabID = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

func tabs() ([]tab, error) {
	var l []any
	if err := getJSON("/json/list", &l); err != nil {
		return nil, err
	}
	var out []tab
	for _, x := range l {
		if t := sub(x); text(t["type"]) == "page" && tabID.MatchString(text(t["id"])) {
			out = append(out, tab{text(t["id"]), text(t["title"]), text(t["url"])})
		}
	}
	return out, nil
}

func find(q string, all []tab) (tab, error) {
	var hit []tab
	low := strings.ToLower(q)
	name, byName := strings.CutPrefix(low, "~")
	if byName && name == "" {
		return tab{}, errors.New("empty tab name")
	}
	if !byName && len(q) < 4 {
		return tab{}, fmt.Errorf("'%s' is neither an http(s) address nor a tab id", q)
	}
	for _, t := range all {
		if byName && (strings.Contains(strings.ToLower(t.title), name) || strings.Contains(strings.ToLower(t.url), name)) ||
			!byName && strings.HasPrefix(strings.ToLower(t.id), low) {
			hit = append(hit, t)
		}
	}
	switch len(hit) {
	case 0:
		return tab{}, fmt.Errorf("no tab matches '%s'", q)
	case 1:
		return hit[0], nil
	}
	return tab{}, fmt.Errorf("%d tabs match '%s', use an id from `fulcrum ls`", len(hit), q)
}

// inTab runs script in an open tab: in the page itself, or in a world of its own.
func inTab(q, js string, alone bool) (obj, error) {
	all, err := tabs()
	if err != nil {
		return nil, err
	}
	t, err := find(q, all)
	if err != nil {
		return nil, err
	}
	conn, err := connect("/devtools/page/" + t.id)
	if err != nil {
		return nil, err
	}
	defer conn.close()
	c := newCDP(conn)
	var out obj
	var failure string
	done := false
	then := func(r obj, e string) { out, failure, done = r, e, true }
	if alone {
		err = c.isolated(t.id, "", js, then)
	} else {
		err = c.send("Runtime.evaluate", evalParams(js), "", then)
	}
	for err == nil && !done {
		var ok bool
		if ok, err = c.step(deadline); err == nil && !ok {
			err = errors.New("timed out")
		}
	}
	if err == nil {
		if failure = or(failure, exception(out)); failure != "" {
			err = errors.New(failure)
		}
	}
	return sub(out["result"]), err
}

func run(args []string) (int, error) {
	switch args[0] {
	case "ls":
		if len(args) != 1 {
			bad("ls takes no arguments")
		}
		all, err := tabs()
		if err != nil {
			return 1, err
		}
		for _, t := range all {
			if asJSON {
				fmt.Println(encode(obj{"id": t.id, "title": t.title, "url": t.url}))
			} else {
				fmt.Printf("%s  %s  %s\n", t.id, first(oneLine(t.title), 50), first(oneLine(t.url), 120))
			}
		}
		return 0, nil
	case "js":
		if len(args) != 3 {
			bad("js needs a tab and a script")
		}
		script := args[2]
		if script == "-" {
			b, err := io.ReadAll(io.LimitReader(os.Stdin, maxMessage+1))
			if err != nil || len(b) > maxMessage {
				return 1, errors.New("could not read the script (limit 64 MB)")
			}
			script = string(b)
		}
		r, err := inTab(args[1], script, false)
		if err != nil {
			return 1, err
		}
		v, ok := r["value"]
		if !ok {
			v, ok = r["unserializableValue"]
		}
		if s, isText := v.(string); isText && !asJSON {
			fmt.Println(clean(s))
		} else if ok {
			fmt.Println(encode(v))
		} else {
			fmt.Println(clean(or(text(r["description"]), or(text(r["type"]), "undefined"))))
		}
		return 0, nil
	case "read":
		if len(args) < 2 {
			bad("read needs an address or a tab")
		}
		return read(args[1:])
	}
	bad("unknown command " + args[0])
	return 2, nil
}

func read(what []string) (code int, err error) {
	// The random mark cannot be guessed by a page, so page text cannot fake the end of its own block.
	var r [4]byte
	rand.Read(r[:])
	mark := hex.EncodeToString(r[:])
	show := func(p *page) {
		if p.err != "" {
			code = 1
		} else if p.partial && code == 0 {
			code = 3
		}
		var notes []string
		if p.note != "" {
			notes = append(notes, p.note)
		}
		if full, _ := num(p.out["n"]); full > maxChars {
			notes = append(notes, fmt.Sprintf("cut at %d of %d characters", maxChars, full))
		}
		if asJSON {
			j := obj{"index": p.index, "source": p.url}
			if p.err != "" {
				j["error"] = p.err
			} else {
				j["text"], j["title"], j["url"] = text(p.out["t"]), text(p.out["title"]), text(p.out["url"])
			}
			if p.status > 0 {
				j["status"] = p.status
			}
			if !p.started.IsZero() {
				j["ms"] = p.ms
			}
			if p.partial {
				j["partial"] = true
			}
			if len(notes) > 0 {
				j["note"] = strings.Join(notes, "; ")
			}
			fmt.Println(encode(j))
			return
		}
		if p.err != "" {
			warn("fulcrum: " + p.url + ": " + p.err)
			return
		}
		if p.status >= 400 {
			notes = append([]string{"HTTP " + strconv.Itoa(p.status)}, notes...)
		}
		extra := ""
		for _, n := range notes {
			extra += " [" + n + "]"
		}
		fmt.Printf("--- %s %s | %s%s\n%s\n--- %s end\n", mark, oneLine(or(text(p.out["url"]), p.url)), oneLine(text(p.out["title"])), oneLine(extra), clean(text(p.out["t"])), mark)
	}
	var pages []*page
	var open []*page
	for i, a := range what {
		p, low := &page{index: i, url: a}, strings.ToLower(a)
		if !strings.Contains(a, "://") && !strings.HasPrefix(low, "javascript:") && !strings.HasPrefix(low, "data:") {
			open = append(open, p)
			continue
		}
		if u, err := url.Parse(a); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			bad("only http and https addresses: " + a)
		}
		pages = append(pages, p)
	}
	for _, p := range open {
		r, err := inTab(p.url, extractJS(), true)
		if errors.Is(err, errInterrupted) {
			return 1, err
		}
		if err != nil {
			p.err = err.Error()
		} else if p.out = sub(r["value"]); p.out["none"] != nil {
			p.err = "nothing matches --select"
		}
		show(p)
	}
	if len(pages) > 0 {
		if err := load(pages, show); err != nil {
			return 1, err
		}
	}
	return code, nil
}

func main() {
	args := parse(os.Args[1:])
	if len(args) == 0 {
		fmt.Println(usage)
		os.Exit(2)
	}
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE) // a closed output pipe must not end us before the tabs are closed
	go func() {
		<-signals
		close(interrupted)
		if !mustCleanUp.Load() {
			os.Exit(130)
		}
	}()
	code, err := run(args)
	if err != nil {
		warn("fulcrum: " + err.Error())
		if code = 1; errors.Is(err, errInterrupted) {
			code = 130
		}
	}
	os.Exit(code)
}
