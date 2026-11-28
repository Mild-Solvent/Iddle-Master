# Ropewalk

One download, every network you have. Ropewalk pulls a single file over all your
connections at once (two Wi-Fi adapters, Ethernet, phone tethering) and joins the
pieces, so a 50 + 120 + 25 Mb/s setup downloads at close to 195 Mb/s.

## How it works

* Every network adapter is a **channel**. Each connection on a channel is bound to that
  adapter's address and, on Windows, pinned to the adapter with `IP_UNICAST_IF`, so the
  routing table cannot move it to another link.
* The file is cut into byte ranges (HTTP `Range` requests). A connection that finishes asks
  for the next range, sized to about two seconds at its own measured speed, so a fast link
  simply comes back more often. When no fresh ranges are left, an idle connection takes the
  far part of the slowest range still running, so a slow link never holds up the end.
* `If-Range` with the server's ETag keeps every piece from the same version of the file.
* A server that ignores `Range` gets one plain stream on one channel (and the window says so).
* Networks that cannot reach the server drop out at the start; a network that keeps failing
  mid-download is dropped and its ranges go to the others.

It does **not** speed up a single stream such as a game session, a voice call or a video.
Those are one TCP connection and can only use one link.

## Use

* Double-click `ropewalk.exe`: the receiver window opens (Edge app window).
* `ropewalk links` lists the networks it will use.
* `ropewalk get <url> [-o file] [-d folder] [-links "Wi-Fi,Wi-Fi 2"] [-c 2] [-sha256 hex]`

Every adapter needs its own internet route (its own gateway), which is normal for Wi-Fi,
Ethernet and USB/Wi-Fi tethering. Windows keeps those routes even when it prefers one link.

## Build

`./build.sh 1.0.0` (cross-compiles on Linux, no cgo). Tests: `go test ./...` (they fake three
links with throttled loopback addresses, so they run on Linux).
