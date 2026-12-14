# scopy

Share one folder of your computer through a link. Paste one line, pick a
folder, and send the link it prints. The person who opens it can browse and
download that folder in their browser, and nothing else on your computer.
Read-only unless you say otherwise.

**Linux and macOS**

```sh
curl -fsSL https://raw.githubusercontent.com/bybrooklyn/scopy/main/get.sh | sh
```

**Windows** (PowerShell)

```powershell
irm https://raw.githubusercontent.com/bybrooklyn/scopy/main/get.ps1 | iex
```

It asks which folder to share and whether they may change things, then prints the link:

```
scopy 0.1.0
  Folder: /home/you/Shared
  Access: read-only (they can browse and download)
  Starting the tunnel...

  Link:  https://quiet-river-sample-words.trycloudflare.com/?key=Xq3...

  Send this link. Anyone who has it can get in, so share it only with them.
  Press Ctrl+C to stop sharing.

  14:02:11  opened    the link   (203.0.113.7)
  14:02:19  download  photos/beach.jpg   (203.0.113.7)
```

Sharing stops when you press Ctrl+C or close the window. The link then stops
working for good; the next run gets a new one.

## Choosing the folder and access up front

```sh
curl -fsSL https://raw.githubusercontent.com/bybrooklyn/scopy/main/get.sh | sh -s -- ~/Shared --write
```

```powershell
& ([scriptblock]::Create((irm https://raw.githubusercontent.com/bybrooklyn/scopy/main/get.ps1))) C:\Share --write
```

| Option | What it does |
| --- | --- |
| `folder` | The folder to share. Without it, scopy asks. |
| `-w`, `--write` | Let them upload (files or whole folders), make folders, rename and delete. Off by default. |
| `--expire 2h` | Stop sharing after a while (`30m`, `2h`, ...). |
| `--lan` | No tunnel: share with devices on your own network only, over plain http. |
| `--port 8080` | Listen on a fixed local port instead of any free one. |
| `--version` | Print the version. |

## What they see

A plain file browser: folders, sizes and dates, a download button on each
file, and a zip download for any folder. Pictures, video, audio, PDFs and
text open in the browser. With `--write` they also get Upload files, Upload
folder (or drag and drop), New folder, Rename and Delete. Large uploads are
fine: they go up in 32 MB pieces and resume after a dropped connection.
While a file is arriving it is stored as `name.scopy-part`, hidden from the
page; if an upload is abandoned, scopy deletes that file when you stop sharing.

## How it stays inside the folder

- **One folder, enforced by the OS.** Every file access goes through Go's
  [`os.Root`](https://pkg.go.dev/os#Root), which refuses `..`, absolute paths
  and symlinks that lead outside the folder (it opens files relative to the
  folder's handle, so it holds even against tricks like swapping in a symlink
  mid-request). Links that point outside are hidden and left out of zips.
- **A secret key.** The link carries a random 128-bit key. Opening it swaps
  the key for an HttpOnly cookie and takes it out of the address bar.
  Without the key, the page says the link doesn't open anything.
- **Read-only by default.** Changes need `--write`. The server refuses every
  change otherwise, and changes also need a header that other websites can't
  send for you.
- **Nothing listens on your network.** In tunnel mode scopy only listens on
  127.0.0.1; the only way in is through the tunnel. Files opened in the
  browser are sandboxed, so an HTML file in the folder can't act as the page.

## How the link works

scopy runs a free [Cloudflare quick tunnel](https://developers.cloudflare.com/cloudflare-one/connections/connect-networks/do-more-with-tunnels/trycloudflare/)
from your computer, so the link works through any home router or firewall
with no setup. It uses `cloudflared` if you have it, or downloads it once
into scopy's cache folder. It ignores any tunnel config you already have.

Things to know:

- Quick tunnels are meant for ad-hoc use, without uptime guarantees, and
  traffic passes through Cloudflare. For sharing inside your home, `--lan`
  skips the tunnel entirely.
- Each run gets a new random address.
- scopy, and the `cloudflared` it downloads, aren't code-signed, so Windows
  SmartScreen or Defender may be wary of them the first time.

## What it leaves on your computer

The program and `cloudflared` live in `~/.cache/scopy` (Linux),
`~/Library/Caches/scopy` (macOS) or `%LOCALAPPDATA%\scopy` (Windows).
Nothing else is installed. Delete that folder to remove scopy. The install
scripts check the download against the release's SHA-256 checksums and skip
it when you already have the latest.

## Building it yourself

Needs Go 1.25 or newer; no other dependencies.

```sh
go build -o scopy .
go test ./...
```

Releases are built by GitHub Actions when a `v*` tag is pushed.
