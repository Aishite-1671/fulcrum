package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

type obj = map[string]any

const maxMessage = 64 << 20

var errTooBig = errors.New("reply over 64 MB, use --select or a narrower script")
var errInterrupted = errors.New("interrupted")

// Accessors for decoded JSON. Anything of the wrong type reads as absent, so odd replies cannot crash the tool.
func str(v any) (string, bool) { s, ok := v.(string); return s, ok }
func text(v any) string        { s, _ := v.(string); return s }
func sub(v any) obj            { o, _ := v.(obj); return o }
func num(v any) (int, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	i, err := strconv.Atoi(n.String())
	return i, err == nil
}
func decode(b []byte, into any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	return d.Decode(into)
}

// conn is one connection to the browser. It can only ever reach 127.0.0.1.
type conn struct {
	c       net.Conn
	r       *bufio.Reader
	msgs    chan []byte
	failed  chan error // closed after one error
	stopped chan struct{}
}

func dial() (*conn, error) {
	c, err := net.DialTimeout("tcp4", "127.0.0.1:"+strconv.Itoa(port), time.Until(deadline))
	if err != nil {
		return nil, fmt.Errorf("no browser on port %d", port)
	}
	c.SetDeadline(deadline)
	return &conn{c: c, r: bufio.NewReaderSize(c, 1<<16)}, nil
}

func (c *conn) request(path, extra string) (string, error) {
	if _, err := fmt.Fprintf(c.c, "GET %s HTTP/1.1\r\nHost: 127.0.0.1:%d\r\n%s\r\n", path, port, extra); err != nil {
		return "", errors.New("browser connection lost")
	}
	var h []byte
	for !bytes.HasSuffix(h, []byte("\r\n\r\n")) {
		b, err := c.r.ReadByte()
		if err != nil {
			return "", errors.New("browser did not answer")
		}
		if h = append(h, b); len(h) > 65536 {
			return "", errors.New("bad reply from browser")
		}
	}
	return string(h), nil
}

func getJSON(path string, into any) error {
	c, err := dial()
	if err != nil {
		return err
	}
	defer c.c.Close()
	h, err := c.request(path, "")
	if err != nil {
		return err
	}
	if !strings.HasPrefix(h, "HTTP/1.1 200") {
		return fmt.Errorf("port %d is not a debug Chrome", port)
	}
	size := -1
	for _, l := range strings.Split(strings.ToLower(h), "\r\n") {
		if v, ok := strings.CutPrefix(l, "content-length:"); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				size = n
			}
		}
	}
	if size < 0 || size > maxMessage {
		return errors.New("bad reply from browser")
	}
	body, err := io.ReadAll(io.LimitReader(c.r, int64(size)))
	if err != nil || len(body) != size || decode(body, into) != nil {
		return errors.New("bad reply from browser")
	}
	return nil
}

// connect opens a DevTools WebSocket and starts reading it in the background.
func connect(path string) (*conn, error) {
	c, err := dial()
	if err != nil {
		return nil, err
	}
	var key [16]byte
	rand.Read(key[:])
	h, err := c.request(path, "Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: "+
		base64.StdEncoding.EncodeToString(key[:])+"\r\nSec-WebSocket-Version: 13\r\n")
	if err == nil && !strings.HasPrefix(h, "HTTP/1.1 101") {
		err = errors.New("the browser refused the connection (tab gone?)")
	}
	if err != nil {
		c.c.Close()
		return nil, err
	}
	c.c.SetDeadline(time.Time{})
	c.msgs, c.failed, c.stopped = make(chan []byte, 64), make(chan error, 1), make(chan struct{})
	go func() {
		for {
			m, err := c.read()
			if err != nil {
				c.failed <- err
				close(c.msgs)
				return
			}
			select {
			case c.msgs <- m:
			case <-c.stopped:
				return
			}
		}
	}()
	return c, nil
}

func (c *conn) close() { close(c.stopped); c.c.Close() }

// read returns the next text message.
func (c *conn) read() ([]byte, error) {
	lost := errors.New("browser closed the connection")
	var whole []byte
	for {
		var h [8]byte
		if _, err := io.ReadFull(c.r, h[:2]); err != nil {
			return nil, lost
		}
		fin, op, size := h[0]&0x80 != 0, h[0]&15, uint64(h[1]&127)
		if h[1]&0x80 != 0 {
			return nil, errors.New("bad frame")
		}
		if size == 126 {
			if _, err := io.ReadFull(c.r, h[:2]); err != nil {
				return nil, lost
			}
			size = uint64(binary.BigEndian.Uint16(h[:2]))
		} else if size == 127 {
			if _, err := io.ReadFull(c.r, h[:8]); err != nil {
				return nil, lost
			}
			size = binary.BigEndian.Uint64(h[:8])
		}
		if size > maxMessage || uint64(len(whole))+size > maxMessage {
			return nil, errTooBig
		}
		// Grows with what really arrives, so a false length cannot reserve memory.
		var b bytes.Buffer
		if n, err := io.CopyN(&b, c.r, int64(size)); err != nil || uint64(n) != size {
			return nil, lost
		}
		switch op {
		case 0, 1, 2:
			if fin && whole == nil {
				return b.Bytes(), nil
			}
			if whole = append(whole, b.Bytes()...); fin {
				return whole, nil
			}
		case 8:
			return nil, lost
		}
		// Pings need no answer: Chrome's DevTools server does not send them.
	}
}

func (c *conn) write(p []byte) error {
	f := make([]byte, 0, len(p)+14)
	f = append(f, 0x81)
	switch {
	case len(p) < 126:
		f = append(f, 0x80|byte(len(p)))
	case len(p) < 65536:
		f = binary.BigEndian.AppendUint16(append(f, 0x80|126), uint16(len(p)))
	default:
		f = binary.BigEndian.AppendUint64(append(f, 0x80|127), uint64(len(p)))
	}
	var m [4]byte
	rand.Read(m[:])
	f = append(f, m[:]...)
	for i, b := range p {
		f = append(f, b^m[i&3])
	}
	c.c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.c.Write(f); err != nil {
		return errors.New("browser connection lost")
	}
	return nil
}

type reply func(r obj, err string)

// cdp speaks the DevTools protocol. All callbacks run inside step, on one goroutine.
type cdp struct {
	*conn
	next            int
	waiting         map[int]reply
	onEvent         func(method string, params obj, session string)
	ignoreInterrupt bool
}

func newCDP(c *conn) *cdp { return &cdp{conn: c, waiting: map[int]reply{}} }

func (c *cdp) send(method string, params obj, session string, then reply) error {
	c.next++
	if params == nil {
		params = obj{}
	}
	m := obj{"id": c.next, "method": method, "params": params}
	if session != "" {
		m["sessionId"] = session
	}
	if then != nil {
		c.waiting[c.next] = then
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return c.write(b)
}

// step handles one message. It returns false when the time passed first.
func (c *cdp) step(until time.Time) (bool, error) {
	stop := interrupted
	if c.ignoreInterrupt {
		stop = nil
	}
	select {
	case <-stop:
		return false, errInterrupted
	default:
	}
	var raw []byte
	var ok bool
	select {
	case raw, ok = <-c.msgs:
	default:
		timer := time.NewTimer(time.Until(until))
		defer timer.Stop()
		select {
		case raw, ok = <-c.msgs:
		case <-timer.C:
			return false, nil
		case <-stop:
			return false, errInterrupted
		}
	}
	if !ok {
		select {
		case err := <-c.failed:
			return false, err
		default:
			return false, errors.New("browser closed the connection")
		}
	}
	var m obj
	if decode(raw, &m) != nil || m == nil {
		return false, errors.New("unreadable reply from the browser")
	}
	if id, ok := num(m["id"]); ok {
		if then := c.waiting[id]; then != nil {
			delete(c.waiting, id)
			e := ""
			if m["error"] != nil {
				if e = text(sub(m["error"])["message"]); e == "" {
					e = "browser error"
				}
			}
			then(sub(m["result"]), e)
		}
	} else if name, ok := str(m["method"]); ok && c.onEvent != nil {
		c.onEvent(name, sub(m["params"]), text(m["sessionId"]))
	}
	return true, nil
}

func evalParams(js string) obj {
	return obj{"expression": js, "returnByValue": true, "awaitPromise": true}
}

// isolated runs script in a world of its own, where the page cannot have replaced any built-in function.
func (c *cdp) isolated(frame, session, js string, then reply) error {
	return c.send("Page.createIsolatedWorld", obj{"frameId": frame, "worldName": "fulcrum"}, session, func(r obj, e string) {
		id, ok := num(r["executionContextId"])
		if !ok {
			if e == "" {
				e = "no context"
			}
			then(nil, e)
			return
		}
		p := evalParams(js)
		p["contextId"] = id
		if err := c.send("Runtime.evaluate", p, session, then); err != nil {
			then(nil, err.Error())
		}
	})
}

// exception returns the error text of a failed script, or "".
func exception(r obj) string {
	d, ok := r["exceptionDetails"].(obj)
	if !ok {
		return ""
	}
	x := sub(d["exception"])
	if s := text(x["description"]); s != "" {
		return s
	}
	if v, ok := x["value"]; ok {
		return fmt.Sprint(v)
	}
	if s := text(d["text"]); s != "" {
		return s
	}
	return "script error"
}
