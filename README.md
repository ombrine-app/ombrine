<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="internal/brand/assets/lockup-dark.svg">
    <img src="internal/brand/assets/lockup.svg" alt="Ombrine" width="320">
  </picture>
</p>

<p align="center"><b>A web browser written from scratch in Go.</b></p>

Ombrine is a desktop web browser with its own engines: HTML, CSS,
JavaScript, SVG, fonts, image decoders, PDF, media, WebRTC and WebAssembly,
written in Go. Page markup, styles, scripts, images and fonts are parsed
by memory-safe Go code, and the network stack uses Go's own TLS. System
video codecs and optional GPU rendering use native code.
It is not built on Blink (Chromium), WebKit (Safari), Gecko
(Firefox) or Ladybird. Ombrine blocks ads and trackers from the start, uses secure DNS and
HTTPS-Only mode in new profiles, and sends no telemetry.

![Ombrine showing an article, with tabs and the bookmarks bar](docs/images/browsing.png)

## Install

[View all releases](../../releases)

| Platform | Download | Run |
|----------|----------|-----|
| **Windows x64** | [Ombrine-x64.7z](../../releases) | Run installer → launch Ombrine |
| **Linux x64** | [Ombrine-Linux-x64.run](../../releases) | `chmod +x` → run installer |
| **macOS Apple Silicon** | [Ombrine-macOS-arm64.dmg](../../releases) | Open DMG → drag to Applications |

On Windows, run the installer or open `ombrine.exe`; on Linux and macOS, run
`ombrine` or `Ombrine.app`. The desktop builds aren't code-signed, so Windows
and macOS ask you to confirm the first time.

## Features

- **Privacy by default:** a built-in content blocker, third-party cookies
  blocked or kept per site, DNS over HTTPS, HTTPS-Only mode, Global Privacy
  Control, phishing and malware lists checked on your computer, and no
  telemetry. Choose Strict, Balanced or Permissive on the welcome page.
- **JavaScript under your control:** one button sets each site to Blocked,
  First-party only or Allowed.
- **JSON modules:** static and dynamic imports with
  `with { type: "json" }`, including in module workers.
- **Tabs your way:** pinned tabs, tab groups, vertical tabs, tab search,
  session restore and Memory Saver.
- **Private windows and containers** to keep sites apart.
- **Password manager with passkeys,** plus address autofill.
- **Reader view, find in page, zoom, dark mode** and forced dark pages.
- **PDF:** a built-in viewer that fills in forms, printing to your printers,
  and PDF export with real text and links.
- **Save pages** as a complete web page, a single MHTML file, HTML or text.
- **Calls:** WebRTC with camera, microphone and screen sharing (on by
  default; turn it off in Settings or with `-no-webrtc`).
- **Media:** VP8, VP9 and AV1 video and the common audio formats decoded in
  Go; H.264 and HEVC through system decoders, with hardware acceleration
  where available.
- **Text mode:** a full browser in your terminal, plus `-dump` to print
  pages as text, JSON or Markdown.
- **AI, on your terms:** an optional assistant panel (off until you add a
  model provider) and an MCP server that lets AI agents drive the browser
  with the permissions you grant.
- **Developer tools** open with F12.
  Expand logged objects, inspect responses and timings, follow a request
  to its JavaScript caller and debug original sources with conditional
  breakpoints. Check CSS rules, layout, accessible names and keyboard
  order, simulate a phone, sample JavaScript call stacks, inspect storage
  and compare memory snapshots. The Engine tools
  show layout boxes, paint commands, JavaScript bytecode, garbage
  collection, resource budgets and rendering diagnostics.
  Headless mode supports screenshots, PDF and saving.
- **Accessibility:** screen reader support on Linux, Windows and macOS,
  keyboard access to the toolbar, tabs and menus, and caret browsing.
  Mobile controls follow system text size, with TalkBack on Android and
  VoiceOver on iOS.

<p align="center">
  <img src="docs/images/welcome.png" alt="The welcome page: choose Strict, Balanced or Permissive" width="49%">
  <img src="docs/images/pdf.png" alt="The PDF viewer filling in a form" width="49%">
</p>

## Supported platforms

| System | Versions | Notes |
|---|---|---|
| Linux | X11 or Wayland, amd64 and arm64 | The standard build uses VA-API (libva) for hardware video and needs glibc. A static build runs anywhere but has no H.264 or GPU WebGL. |
| Windows | 10 and later, amd64 and arm64 | |
| macOS | 12 and later, Apple silicon and Intel | One universal `Ombrine.app`, not notarized (allow it once with Open Anyway). |

From source, Ombrine also builds for other architectures, and for
FreeBSD, NetBSD and OpenBSD, where Superarch's orz packages it.
Android is an early preview: an APK you install yourself.
iPhone and iPad have a native preview too: sign and install the IPA
yourself.

## Quick start

```sh
ombrine                                  # open a window
ombrine https://example.org/             # open a page
ombrine -private                         # a private session, nothing saved
ombrine -text https://example.org/       # browse in the terminal
ombrine -o shot.png https://example.org/ # screenshot without a window
ombrine -dump -reader -markdown URL      # an article as Markdown
```

The first start opens the welcome page, where you choose your privacy
settings. Press Ctrl+T for a new tab, Ctrl+L for the address bar and F9 for
reader view.

## Status and limitations

Ombrine is young: it is an early public release (0.5.0), and many
everyday sites work well. Please know its limits before you rely on it:

- **Web pages share one process, without an operating-system sandbox.**
  Their safety comes from memory-safe parsing and strict limits, not from
  isolating pages in separate processes. Desktop video codecs and GPU
  drivers run in sandboxed helper processes. Android uses a separate
  media process; iOS video decoding runs in the app process. Running
  each tab in its own sandboxed process is an experiment in the
  development version, off by default.
- **Slower on heavy web apps.** JavaScript and WebAssembly run in
  interpreters, without a JIT compiler.
- **WebGL runs in software by default**, so 3D-heavy pages are slow. On
  Linux, sites you allow can use the GPU, in a sandboxed helper process
  (Settings › Site settings › 3D graphics (GPU)).
- **No extensions and no DRM, by design**: no closed decryption module
  runs in the browser, so Netflix, Disney+, Prime Video and Spotify don't
  play. There's no sync either. You have the
  source: to add a feature or customize the browser, change it and
  build your own.
- **Some sites break.** The engines are new; if a page doesn't work, please
  report it.
- **Unsigned desktop builds**, and **no automatic updates, by design**:
  Ombrine checks for security updates weekly by default. You can turn
  checks off in Settings › About. You verify and install releases
  yourself.

## Licence

Ombrine is licensed under the Apache License 2.0. The logo was
made for the project and is under the same licence.
