<div align="center">

# 📸 Media Server

**Self-hosted photo & video gallery — a single Go binary, no database, reachable from anywhere via Cloudflare Tunnel.**

[![Go](https://img.shields.io/badge/Go-1.26-00ADD8?logo=go&logoColor=white)](https://go.dev)
[![PWA](https://img.shields.io/badge/PWA-installable-5A0FC8?logo=pwa&logoColor=white)](#-pwa--offline)
[![Docker](https://img.shields.io/badge/Docker-compose-2496ED?logo=docker&logoColor=white)](#-with-docker-recommended)
[![No database](https://img.shields.io/badge/Database-none-success)](#-architecture)
[![License](https://img.shields.io/badge/License-MIT-green)](#-license)

[🇧🇷 Português](./README.md) · **🇺🇸 English**

</div>

---

## 🎯 What it is

A personal media server built to run at home (PC/WSL) and **securely** expose a library of thousands of photos and videos over the internet — no router port forwarding, no third-party cloud, no database.

The project's focus was **performance on constrained hardware**: the test library holds ~20,000 files on a slow external HDD (WSL2 + drvfs), with only ~7 GB of RAM available. Every engineering decision came out of that constraint.

> **Why does this matter for a portfolio?** The interesting challenge here isn't "list files" — it's making that feel **instant and stable** when the disk is slow, RAM is scarce, and the client might be an iPhone on a mobile network. The [Optimizations](#-optimizations--techniques) and [Real problems I faced](#-real-problems-i-faced-and-how-i-solved-them) sections tell that story.

---

## ✨ Features

| | |
|---|---|
| 🖼️ **Unified gallery** | Images (`jpg/png/gif/webp/bmp`) and videos (`mp4/mov/mkv/webm/avi/m4v/3gp`) in one timeline, sorted by capture date (EXIF) |
| ⚡ **On-demand thumbnails** | Lazy 400px thumbnail generation, cached forever. LQIP *blur-up* for instant perceived load |
| 🎬 **Video thumbnails** | Representative frame extracted via `ffmpeg`, with a timeout for corrupt videos |
| 📱 **Automatic GIF → MP4** | Large GIFs are transcoded to H.264 MP4 (iOS Safari chokes on heavy animated GIFs) |
| 🔒 **Authentication** | Password login with *stateless* HMAC session tokens (90 days), constant-time comparison |
| 🗑️ **Trash** | Soft delete (moves to `.trash`), restore, empty, and batch delete |
| 🔍 **Search + favorites** | Debounced search, favorites persisted in `localStorage` |
| 🎞️ **Slideshow** | Fullscreen presentation with crossfade, video autoplay, keyboard/touch navigation |
| 📲 **PWA + offline** | Installable to the home screen, *service worker* with cache-first app shell and thumbnails |
| 🌐 **Remote access** | Cloudflare Tunnel — public HTTPS without port forwarding |

---

## 🏗️ Architecture

A single Go binary embeds the whole frontend (`go:embed`) and serves the API. There's no database — state lives in a **persisted JSON index** and a **content-addressed thumbnail cache** on disk.

```mermaid
flowchart LR
    subgraph Client
        B["📱 Browser / PWA<br/>(Alpine.js + Service Worker)"]
    end
    subgraph Internet
        CF["☁️ Cloudflare Tunnel<br/>(public HTTPS)"]
    end
    subgraph Server["🖥️ Host (PC / WSL2)"]
        direction TB
        MW["Middleware<br/>auth → gzip"]
        GO["⚙️ Go server<br/>(net/http, no framework)"]
        subgraph Disk["💾 External HDD (slow)"]
            MEDIA[("📂 Media<br/>~20k files")]
            CACHE[("🗂️ Cache<br/>thumbs · index.json · LQIP · dates")]
        end
        MW --> GO
        GO -->|"reads original"| MEDIA
        GO <-->|"thumbs / index"| CACHE
    end
    B <-->|HTTPS| CF <-->|http://localhost:8080| MW
```

### Components

- **Plain `net/http`** — no web framework. Routing via `ServeMux`, middlewares composed by hand (`auth(gzip(mux))`).
- **In-memory file cache** — slice guarded by `sync.RWMutex`; a `fileCacheReady` channel (via `sync.Once`) makes requests wait for the first scan without busy-waiting.
- **Persistent index** — JSON snapshot on disk for instant cold start.
- **Content-addressed cache** — file path → `sha256` → thumbnail/sidecar name. Idempotent and collision-safe.

---

## 🚀 Optimizations & techniques

This is the part worth reading. Each item solves a **measured** bottleneck, not an imagined one.

### 1. Instant cold start: from 23 s → immediate

A `WalkDir` over 20k files on an HDD via drvfs took **~23 seconds** — during which the gallery sat blank. Fix: persist the scan result as `index.json` and, on boot, serve that snapshot with **a single sequential read** (instant) while the real scan runs in the background and refreshes the cache.

```mermaid
sequenceDiagram
    participant U as User
    participant S as Server
    participant D as Disk
    Note over S: boot
    S->>D: read index.json (1 sequential read)
    D-->>S: ~20k files
    S->>S: cache ready ✅ (instant)
    U->>S: GET /api/files
    S-->>U: 200 (responds already)
    par in background
        S->>D: full WalkDir (~23s)
        D-->>S: fresh list
        S->>S: refresh cache + rewrite index.json
    end
```

### 2. Thumbnail generation: lazy, singleflight, and hang-proof

Thumbnails (400px, Catmull-Rom filter, JPEG q82) are generated **on demand** on first visit and cached *immutable* forever. Three tricks make this robust:

```mermaid
flowchart TD
    A["GET /thumb/photo.jpg"] --> B{"cache exists?"}
    B -->|yes| C["serve from disk<br/>Cache-Control: immutable"]
    B -->|no| D{"already generating?<br/>(inflight sync.Map)"}
    D -->|yes| E["await the same result<br/>(singleflight)"]
    D -->|no| F["acquire slot<br/>(genSem — GEN_WORKERS limit)"]
    F --> G["decode + resize<br/>with 30s timeout"]
    G -->|ok| C
    G -->|timeout/error| H["redirect to original"]
```

- **Singleflight** (`inflight sync.Map` + `LoadOrStore`): 50 concurrent requests for the same thumbnail = **one** generation; the rest await the result.
- **Concurrency limiter** (`genSem`, configurable via `GEN_WORKERS`): caps peak RAM — each large JPEG decodes to ~200 MB.
- **Hard 30 s timeout**: a huge/corrupt file can never block a worker forever; the slot is freed even if the decode goroutine is still running, so the queue keeps moving.

### 3. LQIP blur-up — and the trade-off I deliberately *skipped*

The gallery uses LQIP (a blurred 20px placeholder) that fades out when the real thumbnail loads. But embedding the LQIPs in the scan meant reading **thousands of tiny files** off the HDD on every boot → the scan went back to taking minutes. Conscious decision: **do not** embed LQIP in the scan; the thumbnail fade-in already feels smooth. A good example of when *not* to optimize.

### 4. Memory tuning to survive on WSL2

WSL2 had ~7 GB and swaps to the SSD under pressure (thrashing the disk). The app self-limits:

| Variable | Value | Why |
|---|---|---|
| `GOMEMLIMIT` | `1200MiB`–`2200MiB` | GC kicks in before RAM blows up |
| `GOGC` | `40`–`50` | more aggressive GC, smaller footprint |
| `GEN_WORKERS` | `2`–`3` | fewer concurrent decodes = lower peak |
| `mem_limit` (Docker) | `3g` | hard ceiling, never OOM-killed |

### 5. GIF → MP4 for iOS

iOS Safari decodes every frame of animated GIFs into memory and hangs. GIFs are transcoded to H.264 MP4 (`yuv420p`, even dimensions, `+faststart`) which **streams via range requests** and is a fraction of the size.

### 6. Other techniques

- **Atomic writes** everywhere: write to `*.tmp` + `os.Rename` (index, thumbs, JPEGs) — no half-written files on a mid-write crash.
- **Selective gzip** (`BestSpeed`): compresses JSON/HTML, skips binary media (already compressed).
- **Single binary** via `go:embed` of the frontend — deploy is copying one file.
- **Minimal build**: multi-stage Docker, `CGO_ENABLED=0`, `-ldflags="-s -w"`, Alpine base.

---

## 🐞 Real problems I faced (and how I solved them)

> The recruiters' favorite section: actual debugging, not a tutorial.

| # | Problem | Diagnosis | Solution |
|---|---|---|---|
| 1 | Gallery blank for ~23 s on boot | `WalkDir` over 20k files on HDD via drvfs | Persisted JSON index + background scan ([§1](#1-instant-cold-start-from-23-s--immediate)) |
| 2 | Scan went back to taking minutes | Reading thousands of LQIPs during scan | Stop embedding LQIP in scan ([§3](#3-lqip-blur-up--and-the-trade-off-i-deliberately-skipped)) |
| 3 | SSD thrashing, app OOM-killed | Large image decode ~200 MB × workers; SSD swap | `GOMEMLIMIT`/`GOGC` + worker limit ([§4](#4-memory-tuning-to-survive-on-wsl2)) |
| 4 | Heavy videos hung workers forever | Decode/ffmpeg with no time limit | `context.WithTimeout` + release the semaphore slot even if the decode lingers |
| 5 | Large GIFs froze the iPhone | iOS Safari decodes all frames into RAM | Transcode to a streamable MP4 ([§5](#5-gif--mp4-for-ios)) |
| 6 | Sessions dropped on every container restart | Sessions kept in memory only | Stateless HMAC tokens + a signing secret persisted to disk |
| 7 | Rare `panic` during batch delete | File vanished between `WalkDir` and `d.Info()` | Guard against nil `info` — skip the evaporated file |
| 8 | Same thumbnail generated N times under load | No request coalescing | Singleflight via `sync.Map` ([§2](#2-thumbnail-generation-lazy-singleflight-and-hang-proof)) |

---

## 🔐 Security

- **Stateless HMAC sessions** — token `<expiry>.<HMAC-SHA256>`; nothing stored server-side, survives restarts. A 48-byte secret generated with `crypto/rand` and persisted (perm `0600`).
- **Constant-time comparison** (`crypto/subtle`) for password and token — no timing attacks.
- **Anti-brute-force** — 500 ms delay on a wrong password.
- **Cookie** `HttpOnly` + `Secure` + `SameSite=Lax`.
- **Path-traversal protection** — every path goes through `safeJoin`, which confines access to the media root.
- **Secrets out of version control** — all config (paths, password, tunnel token) comes from `.env`, **never committed** (see `.env.example`).

---

## 🧰 Stack

**Backend:** Go 1.26 · `net/http` · [`disintegration/imaging`](https://github.com/disintegration/imaging) (resizing) · [`rwcarlsen/goexif`](https://github.com/rwcarlsen/goexif) (EXIF dates) · `ffmpeg` (video frames, transcode)
**Frontend:** [Alpine.js](https://alpinejs.dev) · Tailwind (CDN) · Service Worker · IntersectionObserver · `localStorage`
**Infra:** Docker (multi-stage, Alpine) · Cloudflare Tunnel

---

## ▶️ Getting started

### 🐳 With Docker (recommended)

The portable way — works on any machine without installing Go or ffmpeg.

```bash
git clone https://github.com/Jeffinp/media-server.git
cd media-server
cp .env.example .env        # set MEDIA_PATH and APP_PASSWORD
docker compose up -d
```

The gallery comes up at `http://localhost:8080`. The `tunnel` service prints a public `*.trycloudflare.com` URL in the logs:

```bash
docker compose logs tunnel | grep trycloudflare
```

### 🧪 Native (WSL/Linux, dev mode)

Requires `go` and `cloudflared` installed. Reads config from `.env`:

```bash
cp .env.example .env        # set paths and password
./start.sh                  # builds, starts server + tunnel, prints the URL
./stop.sh                   # shuts everything down
```

### ⚙️ Environment variables

| Variable | Default | Description |
|---|---|---|
| `MEDIA_PATH` | `./media` | Media library folder (mounted at `/media` in the container) |
| `THUMB_PATH` | `./thumbs` | Thumbnail/index cache (outside the media folder) |
| `APP_PASSWORD` | *(empty)* | Access password. **Empty = no authentication** (not recommended) |
| `PORT` | `8080` | Server port (native mode) |
| `RESCAN_MINUTES` | `30` | Re-scan interval. `0` = boot only |
| `PREGEN_THUMBS` | `0` | `1` = gently pre-generate thumbnails in the background |
| `GEN_WORKERS` | `3` | Concurrent thumbnail generations |
| `GOMEMLIMIT` / `GOGC` | — | Go GC tuning |

---

## 🔌 API

| Method | Route | Description |
|---|---|---|
| `GET` | `/api/files` | List media (from the in-memory cache) |
| `GET` | `/thumb/{path}` | Thumbnail (generated on demand) |
| `GET` | `/media/{path}` | Original file (supports range requests) |
| `GET` | `/gifvideo/{path}` | MP4 version of a GIF |
| `POST` | `/login` · `/logout` | Authentication |
| `GET` | `/api/auth-config` | Reports whether auth is on |
| `DELETE` | `/delete/{path}` | Move a file to trash |
| `POST` | `/api/batch-delete` | Batch delete (≤ 5000) |
| `GET` | `/api/trash` | List the trash |
| `POST` | `/api/trash/restore` · `/api/trash/empty` | Restore / empty |

---

## 📁 Project structure

```
media-server/
├── main.go              # the whole server (~1000 lines, commented)
├── static/              # frontend, embedded in the binary via go:embed
│   ├── index.html       # gallery (Alpine.js)
│   ├── slideshow.html   # fullscreen slideshow
│   ├── login.html       # login screen
│   ├── sw.js            # service worker (offline/PWA)
│   └── manifest.json    # PWA manifest
├── Dockerfile           # multi-stage build (Alpine + ffmpeg)
├── docker-compose.yml   # app + Cloudflare Tunnel
├── start.sh / stop.sh   # native execution on WSL
└── .env.example         # config template
```

---

## 🗺️ Takeaways

- On slow I/O, **a persisted index beats any CPU micro-optimization**.
- Singleflight + semaphore + timeout is the tripod that makes on-demand generation reliable under load.
- The best optimization is sometimes to **remove** work (the LQIP-in-scan case).
- Knowing the client's quirks (iOS Safari + GIF) changes the server architecture.

---

## 📄 License

MIT — feel free to study, use, and adapt.

<div align="center">

Built by [**Jeferson** (@Jeffinp)](https://github.com/Jeffinp) · [🇧🇷 Versão em português](./README.md)

</div>
