# SlopFreeTube

A local, dark-mode, YouTube-style web app for macOS (Intel `x86_64`) that bypasses YouTube's big-channel algorithm, skips YouTube Shorts, and filters out AI-generated slop—with **zero Node.js / npm tooling**.

## Tech Stack
- **Backend:** Go (`net/http`), pure-Go SQLite (`modernc.org/sqlite`), official Google GenAI Go SDK (`google.golang.org/genai`), official YouTube Data API v3 Go client (`google.golang.org/api/youtube/v3`)
- **Frontend:** `templ` (type-safe Go HTML components), Tailwind CSS v4 Standalone CLI (`bin/tailwindcss`), and local HTMX (`static/js/htmx.min.js`)

## The 3-Stage Anti-Slop Funnel
When you select a topic and click **Mine New Videos**:
1. **Stage 1 — Parallel Dual Discovery:**
   - **Track A (Off-Platform Mining):** Gemini + Google Search grounding finds YouTube links recommended by real people on Reddit, Hacker News, specialist forums, and indie blogs.
   - **Track B (YouTube Outlier Crawl):** YouTube Data API v3 searches medium/long-duration uploads for small creators with unusually strong like-to-view and comment-to-view ratios.
2. **Stage 2 — Hard Metadata Filter (Zero LLM Token Cost):**
   - Deduplicates candidates and drops channels over your **Max Subs** slider cap, Shorts/videos shorter than **Min Length** (default ≥ 5 min), daily-upload content farms, and your **Hidden Channels**.
3. **Stage 3 — Multimodal Slop Audit (Gemini 4 Neon):**
   - Passes the shortlist (up to 10 videos per click, skipping videos already verified in SQLite) directly as public YouTube URLs to Gemini 4 Neon, inspecting both video frames and audio with a strict JSON schema (`is_ai_slop`, `authenticity_score`, `one_line_reason`, `red_flags`).
   - Automatically drops AI slop and saves human-verified videos with Gemini's one-line authenticity note to SQLite.

## Quick Start

1. Copy `.env.example` to `.env` and fill in your `GEMINI_API_KEY` and `YOUTUBE_API_KEY` (using your dedicated secondary Google account).
2. Launch SlopFreeTube with one command:

```zsh
make run
```

3. Open **http://localhost:8080** in your browser. Press `Ctrl + C` in Terminal to stop the server.

## Useful Commands
- `make run` — Regenerate templates, compile Tailwind CSS v4, build `./slopfreetube`, and start the server.
- `make build` — Compile everything without starting the server.
- `make test` — Run all SQLite, pipeline, and HTTP tests.
- `make reset-db` — Delete local SQLite database files from the CLI (stop the server first).
- `make clean` — Remove the compiled binary and generated CSS.

## Roadmap
- [x] **Milestone 1:** Go + pure-Go SQLite backend, dark-mode `templ`/Tailwind v4/HTMX UI shell
- [x] **Milestone 2:** Parallel Stage 1 Discovery (Gemini Search grounding + YouTube Data API v3 outlier crawl) & Stage 2 Hard Metadata Filter
- [x] **Milestone 3:** Stage 3 Multimodal Slop Audit (with automatic Free-Tier model fallback, rotating discovery, and deduplication)
- [x] **Milestone 4:** Watch & Search History tracking + YouTube-style **History & Reset** UI controls (**Reset Watch History**, **Reset Search History**, and **Full Database Purge**) + `make reset-db`
