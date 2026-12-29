// ff: fast, read-only page fetching from a debug Chrome. One binary, no daemon, no dependencies.
// Talks to 127.0.0.1 only. Closes every tab it opened and never closes any other tab.
import Foundation

let usage = """
usage: ff [options] ls
       ff [options] read <url | tab>...    text of pages; URLs load in parallel background tabs, then close
       ff [options] js <tab> <script>      run script in an open tab, print the result
  <tab>: id prefix (4+ characters) or ~text found in the tab's title or address
  --port N        debug port (default 9222)
  --timeout MS    whole-command limit (default 15000)
  --wait-for CSS  URL reads: wait until this selector exists
  --select CSS    only the text of matching elements
  --lite          URL reads: skip images, fonts and media
  --max N         characters per page (default 200000)
  --parallel N    tabs at once (default 6)
  --json          machine-readable output
exit: 0 ok, 1 failed, 2 bad usage, 3 text may be incomplete (the note says why)
"""

struct Fail: Error { let msg: String; init(_ m: String) { msg = m } }
func now() -> Double { Double(clock_gettime_nsec_np(CLOCK_UPTIME_RAW)) / 1e6 }   // ms
func warn(_ s: String) { FileHandle.standardError.write((clean(s) + "\n").data(using: .utf8)!) }

// Page text can carry terminal escapes, bidi overrides or invisible "tag" characters. Drop them.
func clean(_ s: String) -> String {
  func bad(_ v: UInt32) -> Bool {
    (v < 32 && v != 9 && v != 10) || (v >= 127 && v < 160) || (v >= 0x202A && v <= 0x202E)
      || (v >= 0x2066 && v <= 0x2069) || (v >= 0xE0000 && v <= 0xE007F)
  }
  if !s.unicodeScalars.contains(where: { bad($0.value) }) { return s }
  var o = String.UnicodeScalarView()
  for u in s.unicodeScalars where !bad(u.value) { o.append(u) }
  return String(o)
}
func oneLine(_ s: String) -> String { clean(s).replacingOccurrences(of: "\n", with: " ").replacingOccurrences(of: "\t", with: " ") }

var interrupted: sig_atomic_t = 0
signal(SIGPIPE, SIG_IGN)
for s in [SIGINT, SIGTERM, SIGHUP] {
  var a = sigaction(); a.__sigaction_u.__sa_handler = { _ in interrupted = 1 }
  sigaction(s, &a, nil)   // no SA_RESTART, so poll() wakes up
}

// MARK: socket, HTTP and WebSocket
final class Sock {
  let fd: Int32
  var buf = [UInt8](), head = 0
  var ignoreInterrupt = false
  let maxMessage = 64 << 20

  init(port: Int) throws {
    fd = socket(AF_INET, SOCK_STREAM, 0)
    guard fd >= 0 else { throw Fail("no socket") }
    var on: Int32 = 1
    setsockopt(fd, IPPROTO_TCP, TCP_NODELAY, &on, 4)
    var a = sockaddr_in()
    a.sin_family = sa_family_t(AF_INET); a.sin_port = in_port_t(port).bigEndian
    a.sin_addr.s_addr = UInt32(0x7F000001).bigEndian   // 127.0.0.1, never anything else
    let r = withUnsafePointer(to: &a) { $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { connect(fd, $0, 16) } }
    guard r == 0 else { Darwin.close(fd); throw Fail("no browser on port \(port)") }
    _ = fcntl(fd, F_SETFL, fcntl(fd, F_GETFL) | O_NONBLOCK)
  }
  deinit { Darwin.close(fd) }

  func ready(_ ev: Int32, _ deadline: Double) throws -> Bool {
    while true {
      if interrupted != 0 && !ignoreInterrupt { throw Fail("interrupted") }
      let left = deadline - now()
      if left <= 0 { return false }
      var p = pollfd(fd: fd, events: Int16(ev), revents: 0)
      let r = poll(&p, 1, Int32(min(left.rounded(.up), 60000)))
      if r > 0 { return true }
      if r < 0 && errno != EINTR { throw Fail("poll failed") }
    }
  }
  func write(_ d: [UInt8], _ deadline: Double) throws {
    var off = 0
    while off < d.count {
      let n = d.withUnsafeBytes { Darwin.write(fd, $0.baseAddress! + off, d.count - off) }
      if n > 0 { off += n; continue }
      guard n < 0, errno == EAGAIN || errno == EINTR else { throw Fail("browser connection lost") }
      if errno == EAGAIN, try !ready(POLLOUT, deadline) { throw Fail("timed out sending") }
    }
  }
  /// Makes sure `n` unread bytes are buffered. False on deadline; buffered bytes are kept.
  func need(_ n: Int, _ deadline: Double) throws -> Bool {
    while buf.count - head < n {
      if head > 0 { buf.removeSubrange(0..<head); head = 0 }
      var got = 0
      let old = buf.count, chunk = max(65536, min(n - old, 4 << 20))
      buf.append(contentsOf: repeatElement(0, count: chunk))
      got = buf.withUnsafeMutableBytes { Darwin.read(fd, $0.baseAddress! + old, chunk) }
      let e = errno
      buf.removeLast(chunk - max(got, 0))
      if got == 0 { throw Fail("browser closed the connection") }
      if got < 0 {
        guard e == EAGAIN || e == EINTR else { throw Fail("browser connection lost") }
        if try !ready(POLLIN, deadline) { return false }
      }
    }
    return true
  }
  func headers(_ deadline: Double) throws -> String {
    var n = 4
    while true {
      guard try need(n, deadline) else { throw Fail("browser did not answer") }
      if let i = (head...(buf.count - 4)).first(where: { buf[$0] == 13 && buf[$0+1] == 10 && buf[$0+2] == 13 && buf[$0+3] == 10 }) {
        let h = String(decoding: buf[head..<i], as: UTF8.self); head = i + 4; return h
      }
      n = buf.count - head + 1
      if n > 65536 { throw Fail("bad reply from browser") }
    }
  }
  func getJSON(_ path: String, _ port: Int, _ deadline: Double) throws -> Any {
    try write(Array("GET \(path) HTTP/1.1\r\nHost: 127.0.0.1:\(port)\r\n\r\n".utf8), deadline)
    let h = try headers(deadline)
    guard h.hasPrefix("HTTP/1.1 200") else { throw Fail("port \(port) is not a debug Chrome") }
    var len = -1
    for l in h.lowercased().components(separatedBy: "\r\n") where l.hasPrefix("content-length:") {
      len = Int(l.dropFirst(15).trimmingCharacters(in: .whitespaces)) ?? -1
    }
    guard len >= 0, len <= maxMessage, try need(len, deadline) else { throw Fail("bad reply from browser") }
    defer { head += len }
    return try JSONSerialization.jsonObject(with: Data(buf[head..<head+len]))
  }
  func upgrade(_ path: String, _ port: Int, _ deadline: Double) throws {
    var key = [UInt8](repeating: 0, count: 16); arc4random_buf(&key, 16)
    try write(Array("GET \(path) HTTP/1.1\r\nHost: 127.0.0.1:\(port)\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: \(Data(key).base64EncodedString())\r\nSec-WebSocket-Version: 13\r\n\r\n".utf8), deadline)
    guard try headers(deadline).hasPrefix("HTTP/1.1 101") else { throw Fail("the browser refused the connection (tab gone?)") }
  }
  func sendFrame(_ op: UInt8, _ p: [UInt8], _ deadline: Double) throws {
    var f = [UInt8](); f.reserveCapacity(p.count + 14)
    f.append(0x80 | op)
    if p.count < 126 { f.append(0x80 | UInt8(p.count)) }
    else if p.count < 65536 { f += [0x80 | 126, UInt8(p.count >> 8), UInt8(p.count & 255)] }
    else { f.append(0x80 | 127); for s in stride(from: 56, through: 0, by: -8) { f.append(UInt8((p.count >> s) & 255)) } }
    var m = [UInt8](repeating: 0, count: 4); arc4random_buf(&m, 4)
    f += m
    for i in 0..<p.count { f.append(p[i] ^ m[i & 3]) }
    try write(f, deadline)
  }
  var partial = [UInt8]()
  /// Next text message, or nil on deadline. A half-received frame stays buffered.
  func message(_ deadline: Double) throws -> [UInt8]? {
    while true {
      guard try need(2, deadline) else { return nil }
      let fin = buf[head] & 0x80 != 0, op = buf[head] & 15, l7 = Int(buf[head+1] & 127)
      guard buf[head+1] & 0x80 == 0 else { throw Fail("bad frame") }
      let hl = l7 < 126 ? 2 : l7 == 126 ? 4 : 10
      guard try need(hl, deadline) else { return nil }
      var len = l7
      if l7 >= 126 {
        var v: UInt64 = 0
        for i in 2..<hl { v = v << 8 | UInt64(buf[head+i]) }
        guard v <= UInt64(maxMessage) else { throw Fail("reply over 64 MB, use --select or a narrower script") }
        len = Int(v)
      }
      guard try need(hl + len, deadline) else { return nil }
      let body = Array(buf[(head+hl)..<(head+hl+len)])
      head += hl + len
      switch op {
      case 0, 1, 2:
        guard partial.count + len <= maxMessage else { throw Fail("reply over 64 MB, use --select or a narrower script") }
        if fin && partial.isEmpty { return body }
        partial += body
        if fin { defer { partial = [] }; return partial }
      case 8: throw Fail("browser closed the connection")
      case 9: try sendFrame(10, body, deadline)
      default: break
      }
    }
  }
}

// MARK: DevTools protocol
typealias Obj = [String: Any]
final class CDP {
  let s: Sock
  var nextID = 1
  var waiting = [Int: (Obj, String?) -> Void]()
  var onEvent: (String, Obj, String) -> Void = { _, _, _ in }
  init(_ s: Sock) { self.s = s }

  func send(_ method: String, _ params: Obj = [:], session: String? = nil, _ then: @escaping (Obj, String?) -> Void = { _, _ in }) throws {
    var m: Obj = ["id": nextID, "method": method, "params": params]
    if let session { m["sessionId"] = session }
    waiting[nextID] = then; nextID += 1
    try s.sendFrame(1, Array(try JSONSerialization.data(withJSONObject: m)), now() + 5000)
  }
  /// Handles one message. False when the deadline passed first.
  func step(_ deadline: Double) throws -> Bool {
    guard let raw = try s.message(deadline) else { return false }
    guard let m = (try? JSONSerialization.jsonObject(with: Data(raw))) as? Obj else {
      throw Fail("unreadable reply (broken Unicode in the result? add .toWellFormed())")
    }
    if let id = m["id"] as? Int {
      waiting.removeValue(forKey: id)?(m["result"] as? Obj ?? [:], (m["error"] as? Obj)?["message"] as? String)
    } else if let e = m["method"] as? String {
      onEvent(e, m["params"] as? Obj ?? [:], m["sessionId"] as? String ?? "")
    }
    return true
  }
  func call(_ method: String, _ params: Obj = [:], _ deadline: Double) throws -> Obj {
    var out: Obj?, err: String?
    try send(method, params) { r, e in out = r; err = e }
    while out == nil { if try !step(deadline) { throw Fail("timed out") } }
    if let err { throw Fail(err) }
    return out!
  }
}

func jsString(_ s: String) -> String {
  String(decoding: try! JSONSerialization.data(withJSONObject: s, options: .fragmentsAllowed), as: UTF8.self)
}
/// {t: text, n: full length, title, url}, or {none: true} when --select matches nothing.
func extractJS(_ select: String?, _ max: Int) -> String {
  let src = select.map { "const e=[...document.querySelectorAll(\(jsString($0)))];if(!e.length)return{none:true,title:document.title,url:location.href};const t=e.map(x=>x.innerText??x.textContent).join('\\n')" }
    ?? "const t=document.body?.innerText??document.documentElement?.textContent??''"
  return "(()=>{\(src);return{t:t.slice(0,\(max)).toWellFormed(),n:t.length,title:document.title.toWellFormed(),url:location.href}})()"
}
func evalParams(_ js: String) -> Obj { ["expression": js, "returnByValue": true, "awaitPromise": true] }
/// Runs script in a world of its own, where the page cannot have replaced any built-in function.
func isolated(_ c: CDP, _ frame: String, _ session: String?, _ js: String, _ then: @escaping (Obj, String?) -> Void) throws {
  try c.send("Page.createIsolatedWorld", ["frameId": frame, "worldName": "ff"], session: session) { r, e in
    guard let ctx = r["executionContextId"] as? Int else { return then([:], e ?? "no context") }
    var p = evalParams(js); p["contextId"] = ctx
    do { try c.send("Runtime.evaluate", p, session: session, then) } catch { then([:], "\(error)") }
  }
}
func exceptionText(_ r: Obj) -> String? {
  guard let d = r["exceptionDetails"] as? Obj else { return nil }
  let x = d["exception"] as? Obj
  return x?["description"] as? String ?? (x?["value"]).map { "\($0)" } ?? d["text"] as? String ?? "script error"
}

// MARK: options
var port = 9222, timeout = 15000.0, maxChars = 200_000, parallel = 6
var lite = false, json = false, waitFor: String?, select: String?
var args = [String]()
func bad(_ m: String) -> Never { warn("ff: " + m); exit(2) }
do {
  var it = CommandLine.arguments.dropFirst().makeIterator(), open = true
  func val(_ n: String) -> String { guard let v = it.next() else { bad("\(n) needs a value") }; return v }
  func num(_ n: String, _ r: ClosedRange<Int>) -> Int {
    guard let v = Int(val(n)), r.contains(v) else { bad("\(n) must be \(r.lowerBound) to \(r.upperBound)") }; return v
  }
  while let a = it.next() {
    if !open || !a.hasPrefix("--") || (args.first == "js" && args.count >= 2) { args.append(a); continue }
    switch a {
    case "--": open = false
    case "--port": port = num(a, 1024...65535)
    case "--timeout": timeout = Double(num(a, 100...300000))
    case "--max": maxChars = num(a, 1...20_000_000)
    case "--parallel": parallel = num(a, 1...16)
    case "--wait-for": waitFor = val(a)
    case "--select": select = val(a)
    case "--lite": lite = true
    case "--json": json = true
    case "--help": print(usage); exit(0)
    default: bad("unknown option \(a)")
    }
  }
}
guard let command = args.first else { print(usage); exit(2) }
let deadline = now() + timeout

// MARK: tabs
struct Tab { let id, title, url: String }
func tabs() throws -> [Tab] {
  guard let l = try Sock(port: port).getJSON("/json/list", port, deadline) as? [Obj] else { throw Fail("bad tab list") }
  return l.compactMap { t in
    guard t["type"] as? String == "page", let id = t["id"] as? String,
          !id.isEmpty, id.allSatisfy({ $0.isASCII && ($0.isLetter || $0.isNumber || $0 == "-") }) else { return nil }
    return Tab(id: id, title: t["title"] as? String ?? "", url: t["url"] as? String ?? "")
  }
}
func find(_ q: String, _ all: [Tab]) throws -> Tab {
  let hit: [Tab]
  if q.hasPrefix("~") {
    let s = q.dropFirst().lowercased()
    guard !s.isEmpty else { throw Fail("empty tab name") }
    hit = all.filter { $0.title.lowercased().contains(s) || $0.url.lowercased().contains(s) }
  } else {
    guard q.count >= 4 else { throw Fail("'\(q)' is neither an http(s) address nor a tab id") }
    hit = all.filter { $0.id.lowercased().hasPrefix(q.lowercased()) }
  }
  guard hit.count == 1 else { throw Fail(hit.isEmpty ? "no tab matches '\(q)'" : "\(hit.count) tabs match '\(q)', use an id from `ff ls`") }
  return hit[0]
}
func inTab(_ t: Tab, _ js: String, alone: Bool = false) throws -> Obj {
  let s = try Sock(port: port)
  try s.upgrade("/devtools/page/\(t.id)", port, deadline)
  let c = CDP(s)
  var r = Obj()
  if alone {
    var done = false, err: String?
    try isolated(c, t.id, nil, js) { r = $0; err = $1; done = true }
    while !done { if try !c.step(deadline) { throw Fail("timed out") } }
    if let err { throw Fail(err) }
  } else { r = try c.call("Runtime.evaluate", evalParams(js), deadline) }
  if let x = exceptionText(r) { throw Fail(x) }
  return r["result"] as? Obj ?? [:]
}

// MARK: loading URLs
final class Page {
  let index: Int, url: String
  var target = "", session = "", started = 0.0, status = 0, mime = ""
  var open = [String: Double]()          // requests that can still change the text -> when to stop waiting for them
  var body = [String: Int]()             // answered requests -> bytes still to come (-1 unknown)
  var arrived = false, lastNet = 0.0, firstProbe = 0.0, nextProbe = 0.0
  var probing = false, seen = "", extracting = false, done = false, peeked = false, partial = false
  var out = Obj(), error: String?, note: String?
  init(_ i: Int, _ u: String) { index = i; url = u }
}
let quiet = 60.0, gap = 40.0, stale = 3000.0, idle = 1000.0, churn = 1500.0
let matters: Set<String> = ["Document", "Script", "XHR", "Fetch", "Stylesheet"]

func load(_ pages: [Page], finished: @escaping (Page) -> Void) throws {
  let s = try Sock(port: port)
  guard let v = try s.getJSON("/json/version", port, deadline) as? Obj,
        let ws = v["webSocketDebuggerUrl"] as? String, let r = ws.range(of: "/devtools/browser/") else { throw Fail("port \(port) is not a debug Chrome") }
  let path = String(ws[r.lowerBound...])
  guard path.allSatisfy({ $0.isASCII && ($0.isLetter || $0.isNumber || $0 == "/" || $0 == "-") }) else { throw Fail("odd browser address") }
  try s.upgrade(path, port, deadline)
  let c = CDP(s)
  var bySession = [String: Page](), queue = pages[...], active = [Page](), creating = 0, trouble: Error?
  func attempt(_ f: () throws -> Void) { do { try f() } catch { trouble = trouble ?? error } }

  // Runs on every way out: closes our tabs and waits for Chrome to confirm.
  defer {
    s.ignoreInterrupt = true
    let end = now() + 2000
    while creating > 0, (try? c.step(end)) == true {}
    var left = 0
    for p in pages where !p.target.isEmpty {
      if (try? c.send("Target.closeTarget", ["targetId": p.target], { _, _ in left -= 1 })) != nil { left += 1 }
      p.target = ""
    }
    while left > 0, (try? c.step(end)) == true {}
    if left > 0 || creating > 0 { warn("ff: \(left + creating) tab(s) may still be open, check `ff ls`") }
  }

  func finish(_ p: Page, _ e: String? = nil) {
    guard !p.done else { return }
    p.done = true; p.error = e
    p.out["ms"] = Int(now() - p.started)
    active.removeAll { $0 === p }
    bySession[p.session] = nil
    if !p.target.isEmpty { let t = p.target; attempt { try c.send("Target.closeTarget", ["targetId": t]) { _, _ in p.target = "" } } }
    finished(p)
  }
  func extract(_ p: Page) {
    p.extracting = true
    attempt { try isolated(c, p.target, p.session, extractJS(select, maxChars)) { r, e in
      guard !p.done else { return }
      if e != nil { p.extracting = false; p.seen = ""; p.nextProbe = now() + gap; return }   // page navigated away, try again
      if let x = exceptionText(r) { return finish(p, x) }
      p.out = (r["result"] as? Obj)?["value"] as? Obj ?? [:]
      finish(p, p.out["none"] != nil ? "nothing matches --select" : nil)
    } }
  }
  func start(_ p: Page) {
    p.started = now(); active.append(p); creating += 1
    attempt { try c.send("Target.createTarget", ["url": "about:blank", "background": true]) { r, e in
      creating -= 1
      guard let id = r["targetId"] as? String else { return finish(p, e ?? "could not open a tab") }
      p.target = id
      attempt { try c.send("Target.attachToTarget", ["targetId": id, "flatten": true]) { r, e in
        guard let sid = r["sessionId"] as? String else { return finish(p, e ?? "could not attach") }
        p.session = sid; bySession[sid] = p; p.lastNet = now()
        var pat: [Obj] = [["resourceType": "Document", "requestStage": "Response"]]
        if lite { for t in ["Image", "Font", "Media"] { pat.append(["resourceType": t, "requestStage": "Request"]) } }
        attempt {
          try c.send("Page.enable", session: sid)
          try c.send("Network.enable", session: sid)
          try c.send("Network.setBypassServiceWorker", ["bypass": true], session: sid)   // every document passes the check below
          try c.send("Fetch.enable", ["patterns": pat], session: sid)
          // The page behaves as if visible. Navigate only once this is confirmed: sent together, the two
          // crash the page in about half of all loads (Chrome 159, test/rate.mjs).
          try c.send("Emulation.setFocusEmulationEnabled", ["enabled": true], session: sid) { _, e in
            if let e { return finish(p, e) }
            attempt { try c.send("Page.navigate", ["url": p.url], session: sid) { r, e in
              if let e = e ?? r["errorText"] as? String { return finish(p, p.error ?? e) }
              p.arrived = true; p.lastNet = now()
            } }
          }
        }
      } }
    } }
  }
  c.onEvent = { m, a, sid in
    guard let p = bySession[sid] else { return }
    let id = a["requestId"] as? String ?? "", main = a["frameId"] as? String == p.target
    switch m {
    case "Network.requestWillBeSent":
      if matters.contains(a["type"] as? String ?? "") { p.open[id] = now() + stale; p.body[id] = nil; p.lastNet = now() }
    case "Network.responseReceived":
      if main, a["type"] as? String == "Document", let r = a["response"] as? Obj { p.status = r["status"] as? Int ?? 0 }
      guard p.open[id] != nil, let r = a["response"] as? Obj else { break }
      if r["mimeType"] as? String == "text/event-stream" { p.open[id] = nil; break }   // never finishes, so don't wait
      // Chrome never reports a response as finished when the page ignores its body, so count the bytes too.
      let h = r["headers"] as? [String: String] ?? [:]
      func header(_ n: String) -> String? { h.first { $0.key.lowercased() == n }?.value }
      let left = header("content-encoding") == nil ? Int(header("content-length") ?? "") ?? -1 : -1
      p.body[id] = left; p.open[id] = left == 0 ? nil : now() + idle; p.lastNet = now()
    case "Network.dataReceived":
      guard p.open[id] != nil, let left = p.body[id] else { break }
      p.open[id] = now() + idle; p.lastNet = now()
      if left > 0 {
        p.body[id] = left - (a["dataLength"] as? Int ?? 0)
        if p.body[id]! <= 0 { p.open[id] = nil }
      }
    case "Network.loadingFinished", "Network.loadingFailed":
      if p.open.removeValue(forKey: id) != nil { p.lastNet = now() }
    case "Page.frameNavigated":
      if let f = a["frame"] as? Obj, f["parentId"] == nil { p.seen = ""; p.firstProbe = 0; p.peeked = false; p.lastNet = now() }
    case "Page.javascriptDialogOpening":
      attempt { try c.send("Page.handleJavaScriptDialog", ["accept": false], session: sid) }
    case "Inspector.targetCrashed": finish(p, "the page crashed")
    case "Fetch.requestPaused":
      let type = a["resourceType"] as? String ?? "", code = a["responseStatusCode"] as? Int
      var refuse: String?
      if type != "Document" { refuse = "" }   // --lite
      else if let code, !(300..<400).contains(code) {
        var h = [String: String]()
        for x in a["responseHeaders"] as? [Obj] ?? [] { h[(x["name"] as? String ?? "").lowercased()] = (x["value"] as? String ?? "").lowercased() }
        let mime = (h["content-type"] ?? "").split(separator: ";").first.map { $0.trimmingCharacters(in: .whitespaces) } ?? ""
        let text = mime.isEmpty || mime.hasPrefix("text/") || mime.hasSuffix("json") || mime.hasSuffix("xml") || mime == "application/javascript"
        if (h["content-disposition"] ?? "").hasPrefix("attachment") { refuse = "this address is a file download, not a page" }
        else if !text { refuse = "not a text page (\(mime))" }
      }
      attempt {
        if let refuse {
          if main && !refuse.isEmpty { p.error = refuse }
          try c.send("Fetch.failRequest", ["requestId": id, "errorReason": refuse.isEmpty ? "BlockedByClient" : "Aborted"], session: sid)
        } else if let code, !(300..<400).contains(code), let old = a["responseHeaders"] as? [Obj] {
          // Pages can start downloads from script. Chrome's download setting would hit every tab, so instead this
          // document is handed over with a sandbox rule that lacks allow-downloads (test/dl-options.mjs).
          // It also stops popups and dialogs. Frames inside the page inherit it.
          try c.send("Fetch.getResponseBody", ["requestId": id], session: sid) { r, e in
            guard !p.done else { return }
            guard let body = r["body"] as? String else { return main ? finish(p, "could not read the page: \(e ?? "no body")") : () }
            let b64 = r["base64Encoded"] as? Bool == true ? body : Data(body.utf8).base64EncodedString()
            let drop: Set<String> = ["content-encoding", "content-length", "transfer-encoding"]   // the body is already unpacked
            let keep = old.filter { !drop.contains(($0["name"] as? String ?? "").lowercased()) }
            let rule = ["name": "Content-Security-Policy", "value": "sandbox allow-scripts allow-same-origin allow-forms"]
            attempt { try c.send("Fetch.fulfillRequest", ["requestId": id, "responseCode": code, "responseHeaders": keep + [rule], "body": b64], session: sid) { _, e in
              if let e, main { finish(p, "could not protect the page: \(e)") }
            } }
          }
        } else { try c.send("Fetch.continueRequest", ["requestId": id], session: sid) }
      }
    default: break
    }
  }
  /// Decides whether a page is ready; returns when to look again.
  func tick(_ p: Page) -> Double {
    if p.done || p.session.isEmpty || !p.arrived || p.probing || p.extracting { return .infinity }
    let t = now()
    if waitFor == nil {   // with --wait-for the selector alone decides
      if let first = p.open.values.filter({ $0 > t }).min() { return first }
      // One early look: a page without scripts cannot change once loaded, so it needs no settling time.
      if t < p.lastNet + quiet && p.peeked { return p.lastNet + quiet }
    }
    if t < p.nextProbe { return p.nextProbe }
    p.peeked = true
    if p.firstProbe == 0 { p.firstProbe = t }
    p.probing = true
    let have = waitFor.map { "!!document.querySelector(\(jsString($0)))" } ?? "true"
    let netThen = p.lastNet
    attempt { try isolated(c, p.target, p.session, "[document.readyState!=='loading'&&\(have),document.getElementsByTagName('*').length+':'+(document.body?.textContent.length??0),document.scripts.length===0&&!document.querySelector('[onload],[onerror],meta[http-equiv=refresh i]')]") { r, e in
      p.probing = false
      p.nextProbe = now() + gap
      guard !p.done, e == nil else { return }
      if let x = exceptionText(r) { return finish(p, x) }
      guard let v = (r["result"] as? Obj)?["value"] as? [Any], v.count == 3, let ok = v[0] as? Bool, let print = v[1] as? String, let plain = v[2] as? Bool else { return }
      let same = print == p.seen && (waitFor != nil || p.lastNet == netThen)
      p.seen = print
      if !ok { p.firstProbe = 0; return }
      if waitFor == nil && plain && p.open.isEmpty { return extract(p) }
      if same {
        if waitFor == nil && !p.open.isEmpty { p.note = "\(p.open.count) request(s) still open, text may be incomplete"; p.partial = true }
        extract(p)
      }
      else if now() - p.firstProbe > churn { p.note = "page keeps changing, this is a snapshot"; p.partial = true; extract(p) }
    } }
    return .infinity
  }

  while !(queue.isEmpty && active.isEmpty) {
    while active.count < parallel, let p = queue.popFirst() { start(p) }
    var wake = deadline
    for p in active { wake = min(wake, tick(p)) }
    if let trouble { throw trouble }
    if active.isEmpty { continue }
    if try !c.step(wake), now() >= deadline { break }
  }
  if let trouble { throw trouble }
  // Out of time: take whatever is there, flagged as partial.
  let grace = now() + 700
  for p in active where !p.session.isEmpty && p.arrived && !p.extracting {
    p.note = waitFor.map { "timed out before '\($0)' appeared, partial text" } ?? "timed out, partial text"
    p.partial = true
    extract(p)
  }
  while active.contains(where: { $0.extracting }), try c.step(grace) {}
  for p in active { finish(p, "timed out") }
  for p in queue { p.done = true; p.error = "timed out before it started"; finished(p) }
}

// MARK: commands
func emit(_ o: Obj) {
  let d = try! JSONSerialization.data(withJSONObject: o, options: [.sortedKeys, .withoutEscapingSlashes])
  print(clean(String(decoding: d, as: UTF8.self)))
}
do {
  switch command {
  case "ls":
    guard args.count == 1 else { bad("ls takes no arguments") }
    for t in try tabs() {
      json ? emit(["id": t.id, "title": t.title, "url": t.url]) : print("\(t.id)  \(oneLine(t.title).prefix(50))  \(oneLine(t.url).prefix(120))")
    }
  case "js":
    guard args.count == 3 else { bad("js needs a tab and a script") }
    let r = try inTab(find(args[1], tabs()), args[2])
    let v = r["value"] ?? r["unserializableValue"]
    if let s = v as? String, !json { print(clean(s)) }
    else if let v {
      print(clean(String(decoding: try JSONSerialization.data(withJSONObject: v, options: [.fragmentsAllowed, .sortedKeys, .withoutEscapingSlashes]), as: UTF8.self)))
    } else { print(clean(r["description"] as? String ?? r["type"] as? String ?? "undefined")) }
  case "read":
    guard args.count >= 2 else { bad("read needs an address or a tab") }
    // The random mark cannot be guessed by a page, so page text cannot fake the end of its own block.
    let mark = String(format: "%08x", arc4random())
    var code: Int32 = 0
    func show(_ i: Int, _ src: String, _ o: Obj, _ err: String?, _ note: String?, _ status: Int, _ partial: Bool = false) {
      if err != nil { code = 1 } else if partial && code == 0 { code = 3 }
      let text = o["t"] as? String ?? "", full = o["n"] as? Int ?? 0
      let cut = full > maxChars ? "cut at \(maxChars) of \(full) characters" : nil
      if json {
        var j: Obj = ["index": i, "source": src]
        if let err { j["error"] = err } else { j["text"] = text; j["title"] = o["title"]; j["url"] = o["url"] }
        if status > 0 { j["status"] = status }
        if let ms = o["ms"] { j["ms"] = ms }
        let n = [note, cut].compactMap { $0 }
        if partial { j["partial"] = true }
        if !n.isEmpty { j["note"] = n.joined(separator: "; ") }
        return emit(j)
      }
      if let err { return warn("ff: \(src): \(err)") }
      let extra = [status >= 400 ? "HTTP \(status)" : nil, note, cut].compactMap { $0 }.map { " [\($0)]" }.joined()
      print("--- \(mark) \(oneLine(o["url"] as? String ?? src)) | \(oneLine(o["title"] as? String ?? ""))\(oneLine(extra))\n\(clean(text))\n--- \(mark) end")
      fflush(stdout)
    }
    var pages = [Page](), all: [Tab]?
    for (i, a) in args.dropFirst().enumerated() {
      if a.contains("://") || a.lowercased().hasPrefix("javascript:") || a.lowercased().hasPrefix("data:") {
        guard let u = URLComponents(string: a), ["http", "https"].contains(u.scheme?.lowercased() ?? ""), !(u.host ?? "").isEmpty else { bad("only http and https addresses: \(a)") }
        pages.append(Page(i, a)); continue
      }
      do {
        if all == nil { all = try tabs() }
        let t = try find(a, all!)
        let o = try inTab(t, extractJS(select, maxChars), alone: true)["value"] as? Obj ?? [:]
        show(i, a, o, o["none"] != nil ? "nothing matches --select" : nil, nil, 0)
      } catch let f as Fail { show(i, a, [:], f.msg, nil, 0) }
    }
    if !pages.isEmpty { try load(pages) { show($0.index, $0.url, $0.out, $0.error, $0.note, $0.status, $0.partial) } }
    fflush(stdout)
    exit(code)
  default: bad("unknown command \(command)")
  }
} catch {
  fflush(stdout)
  warn("ff: " + ((error as? Fail)?.msg ?? "\(error)"))
  exit(interrupted != 0 ? 130 : 1)
}
