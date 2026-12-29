# Fulcrum

Fulcrum reads the text of web pages through a Chrome that is running with a debug port. It is one small program with no
background process and no dependencies, for macOS, Linux and Windows. It suits scripts and AI agents that need page
text quickly.

It reads pages. It has no click, type or form commands; `fulcrum js` runs your own script in an open tab if you need that.

## Install

With [Go](https://go.dev/dl/) 1.22 or newer:

```sh
go install github.com/Aishite-1671/fulcrum@latest
```

Then start a separate Chrome with a debug port and its own profile:

```sh
# macOS
"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome" --remote-debugging-port=9222 --user-data-dir="$HOME/.fulcrum-chrome" &
# Linux
google-chrome --remote-debugging-port=9222 --user-data-dir="$HOME/.fulcrum-chrome" &
# Windows (PowerShell)
& "C:\Program Files\Google\Chrome\Application\chrome.exe" --remote-debugging-port=9222 --user-data-dir="$HOME\.fulcrum-chrome"
```

## Use

```sh
fulcrum read https://example.com                    # one page
fulcrum read https://a.example https://b.example    # several at once
fulcrum --wait-for '#results' read https://example.com/search
fulcrum ls                                          # open tabs
fulcrum read '~part of a tab title'                 # an open tab
fulcrum js '~tab title' - < script.js           # run a long script from a file
fulcrum --help
```

Exit codes: 0 ok, 1 failed, 2 bad usage, 3 the text may be incomplete (the note says why).

## How it decides a page is ready

It does not wait for images or fonts. It waits until the page's scripts and data requests are done and the content has
stopped changing. A page without scripts is read as soon as it has loaded. If a request never finishes or the page
never settles, you get the text so far with a note and exit code 3.

## Security

What it does:

- connects only to 127.0.0.1
- opens only http and https addresses, and closes the tabs it opened
- blocks downloads, popups and dialogs in those tabs, without changing settings for your other tabs
- reads text from an isolated context, so page scripts cannot swap out the functions it uses
- removes terminal escape codes, text-direction overrides and invisible tag characters from output
- puts a random mark around each page's text, so a page cannot fake where its text ends

What you need to know:

- **Any program on your computer can control a Chrome that has a debug port open.** That is how Chrome works, with or
  without this tool. Use a separate profile and close it when you are done.
- Pages open with the logins of that Chrome profile. Opening an address can have effects on a site you are logged in to.
- It does not block addresses on your own computer or local network. Do not pass it addresses you do not trust.
- `fulcrum js` can do anything the page can do. Never run script from a source you do not trust.
- Page text is untrusted. If you hand it to an AI model, treat it as data, never as instructions.
- Killing it by force (`kill -9`, or ending the task on Windows) leaves the tabs it was reading open.

No independent security audit has been done.

## Limits

- Tested with Google Chrome 159 on macOS (Apple silicon), Ubuntu 26.04 and Windows Server 2025. The interrupt tests do not
  run on Windows.
- It uses the Chrome DevTools Protocol. Other Chromium browsers may work but have not been tested. Firefox and Safari
  do not work.
- Text inside iframes is not read. Content that a timer adds later needs `--wait-for`.
- The added sandbox rule can break the odd page that depends on popups or plugins.

## Tests

Needs Node 22 or newer. The tests use a throwaway Chrome with an empty profile, and briefly write one small file to
your Downloads folder to check that other tabs can still download.

```sh
go build -o bin/ .
node test/sandbox.mjs up
node test/run.mjs         # behaviour and security cases
node test/hostile.mjs     # 1,800 runs against a fake browser that sends garbage
node test/sandbox.mjs down
```

## Licence

MIT
