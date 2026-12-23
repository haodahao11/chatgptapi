<p align="center">
  <img src="web-vue/public/logo.svg" width="112" alt="ChatGPT2API logo" />
</p>

<h1 align="center">ChatGPT2API</h1>

<p align="center">Expose supported ChatGPT Web capabilities through OpenAI-compatible APIs, with a self-hosted console for multi-account orchestration and image workflows.</p>

<p align="center">
  <a href="./README.md">简体中文</a> · <strong>English</strong>
</p>

<p align="center">
  <img src="https://img.shields.io/badge/version-v3.3.43-111827" alt="Version v3.3.43" />
  <img src="https://img.shields.io/badge/Python-3.13-3776AB?logo=python&logoColor=white" alt="Python 3.13" />
  <img src="https://img.shields.io/badge/Vue-3-4FC08D?logo=vue.js&logoColor=white" alt="Vue 3" />
  <img src="https://img.shields.io/badge/PostgreSQL-18-4169E1?logo=postgresql&logoColor=white" alt="PostgreSQL 18" />
  <img src="https://img.shields.io/badge/Docker-ready-2496ED?logo=docker&logoColor=white" alt="Docker ready" />
  <a href="./LICENSE"><img src="https://img.shields.io/badge/License-AGPL--3.0-blue" alt="License AGPL-3.0" /></a>
</p>

<p align="center">
  <a href="https://github.com/haodahao11/chatgptapi/releases/tag/v3.3.43">v3.3.43 Release</a>
  · <a href="./CHANGELOG.md">Changelog</a>
  · <a href="./docs/README.md">Documentation</a>
</p>

> [!IMPORTANT]
> `v3.3.11` is a new release baseline. The remote `main` history has been consolidated, and older source history, Git tags, releases, and container images are no longer maintained as part of the current release line. Version 3.0 uses a new Application Database and cannot read the distributed storage used by 2.x directly. Reconfigure the service or re-import accounts after upgrading.

> [!WARNING]
> This project accesses ChatGPT Web text, image, and file-generation capabilities through reverse engineering and is not an official OpenAI service. Upstream changes may break these interfaces or cause account restrictions and temporary or permanent bans; do not use important, frequently used, or high-value accounts.
>
> Users must understand the technical, account, and compliance risks and comply with OpenAI's terms and applicable laws. Bulk abuse, malicious competition, account theft, fraud, harassment, and the generation or distribution of illegal, violent, sexual, or minor-related content are strictly prohibited. Users assume all risks and consequences.

## Quick Start

### One-click installer

```bash
curl -fsSL https://raw.githubusercontent.com/haodahao11/chatgptapi/main/deploy/install.sh | sudo bash
```

The installer lets you choose SQLite, a local PostgreSQL 18 container, or an existing PostgreSQL URL. SQLite requires no additional service. Local PostgreSQL is started and persisted automatically through Compose.

To install the fixed `v3.3.43` release:

```bash
curl -fsSL https://raw.githubusercontent.com/haodahao11/chatgptapi/v3.3.43/deploy/install.sh | sudo bash -s -- --branch v3.3.43
```

To pin an existing Compose deployment, set `CHATGPT2API_IMAGE=ghcr.io/haodahao11/chatgptapi:v3.3.43` in `.env`, then run `docker compose pull app` followed by `docker compose up -d app`. Confirm that the image build and publish have completed first. Private source repositories and images require appropriate read permissions.

### Docker Compose

SQLite is used by default:

```bash
git clone https://github.com/haodahao11/chatgptapi.git
cd chatgptapi
cp .env.example .env
# Edit .env and set a private CHATGPT2API_AUTH_KEY
test -f config.json || printf '{}\n' > config.json
docker compose up -d
```

| Endpoint | Address |
| :--- | :--- |
| Admin console | `http://localhost:3000` |
| OpenAI-compatible API | `http://localhost:3000/v1` |
| Data directory | `./data` |

`CHATGPT2API_AUTH_KEY` in `.env` takes precedence over `auth-key` in `config.json`. Compose uses a dedicated runtime volume for console-managed online updates. Console settings, upstream accounts, user keys, call records, and metrics are stored in the Application Database. Do not commit local `.env`, `config.json`, or `data/` files.

Sign in as an administrator and select the version indicator in the header to check for updates. Standard Compose deployments support in-console updates. When a new version is available, the dialog also provides copyable image-pull and service-recreation commands. The application only displays/copies commands; it does not receive Docker control access. For PostgreSQL Compose overlays or custom deployments, use the matching instructions in the [deployment guide](./docs/deployment.md).

### PostgreSQL 18

Set `POSTGRES_PASSWORD` in `.env`, then layer the PostgreSQL Compose file over the base stack:

```bash
docker compose -f docker-compose.yml -f docker-compose.postgres.yml up -d
```

This configuration uses `postgres:18-alpine`, persists data in a named volume, and does not expose the database port by default. To use an existing PostgreSQL server, set:

```env
DATABASE_URL=postgresql://user:password@host:5432/database
```

See the [deployment guide](./docs/deployment.md) for upgrades, backups, PostgreSQL setup, and troubleshooting.

## Project Scope

ChatGPT2API is continuously developed from [basketikun/chatgpt2api](https://github.com/basketikun/chatgpt2api). It uses the ChatGPT Web protocol to expose the OpenAI-compatible interfaces implemented by this project.

## Capabilities

Shared UI components, themes, and interaction primitives come from [yukkcat/nanocat-ui](https://github.com/yukkcat/nanocat-ui). This repository owns the product pages, backend state projections, and domain workflows.

| | Area | Capabilities |
| :---: | :--- | :--- |
| 🔌 | API gateway | Chat Completions, Responses, Messages, search, image generation and editing, PPT/PSD generation, and unified editable-file tasks |
| 💬 | Chat and image studio | Text chat, web search, text-to-image, image-to-image, multiple references, local editing, Markdown, syntax highlighting, citations, and reasoning effort |
| 👥 | Account management | Manual, OAuth, Access Token, Session JSON, CPA, remote CPA, and Sub2API imports, plus search, filters, groups, exports, and batch actions |
| 🔑 | Credentials and quotas | Separate AT/RT states, RT-based AT renewal, plan/quota sync, per-user-key chat/image quotas and concurrency limits, and invalid-account handling |
| ⚙️ | Scheduling and concurrency | Multi-account selection, account-processing concurrency, per-account image concurrency, parallel images, account switching, quotas, and rate-limit state |
| 🌐 | Proxy egress | Account and account-group proxies, multi-egress proxy groups, per-node image concurrency, rotation, default and fallback egress, and connectivity checks |
| 📊 | Logs and monitoring | Persisted call records, active requests, recent and slow requests, account switches, egress details, image step states, failure locations, copyable redacted diagnostics for each failed attempt, bounded exception traces, and combined refreshes |
| 🖼️ | Images and files | Local, WebDAV, multiple R2 targets, and CF image hosting; actual GIF/SVG formats, gallery, tags, thumbnails, downloads, ZIP archives, cleanup, PPT/PSD artifacts, and optional image upscaling |
| ✨ | Prompt library | Local prompt assets, cloud-source synchronization, categorized selection, and source health |
| 💾 | Data and backups | SQLite, PostgreSQL 18, manual settings JSON backups, retention policies, request trends, success rates, and model metrics |
| 🖥️ | Admin console | Dashboard, accounts, proxies, logs, monitoring, gallery, image generation with separate chat history, settings, and version checks; supports online updates or copyable Compose image-update commands |

GIF requests whose downloaded content is not GIF use the dedicated `image_output_format_mismatch` error code. Admin diagnostics include the expected format, detected format, and file size in bytes; end users continue to receive the generic error message.

Settings → Basic configuration provides separate retention periods in hours and cleanup intervals in minutes for images and logs. Both intervals default to 30 minutes, with a minimum of 1 minute. Saving a cleanup policy triggers its cleanup once, then follows that category's interval without restarting. CF-hosted gallery records follow image retention and scheduling; cleanup removes their records, tags, and thumbnail caches while preserving the hosted originals. Previews count CF records separately without extra image-host requests.

## Changes in v3.3.43

- Ordinary API calls now renew, settle, and release quota through the reservation object, removing reliance on the obsolete settlement callback.

## Changes in v3.3.42

- Fix HTTP 500 errors during image-task submission caused by serializing a runtime quota reservation object into task JSON. Persist only the reservation ID while retaining the runtime object for execution and refund settlement.

## Changes in v3.3.39

- Restore image-quality selection for generation and editing: Auto, Low, Medium, and High, with Medium as the default.
- Order output formats as JPG, WebP, PNG, GIF, and SVG, default to JPG, and explicitly send the selected format with each request.

## Changes in v3.3.38

- Download input image URLs directly without the image-generation proxy egress, while preserving public-address validation and existing image-storage and hosting network behavior.
- Use “New image” for new image conversations and restore reference images only for the selected history item.
- Include protocol identifiers in Chat Completions and Responses text cache keys to prevent incompatible cross-protocol cache hits.

## Changes in v3.3.37

- Image generation and chat now have independent history lists, active conversations, and delete/clear actions. After upgrading, all existing conversations remain in image history and chat history starts empty.

## Changes in v3.3.36

- Separate composer mode choices by navigation: image generation shows a fixed Image mode label without a dropdown; chat keeps Chat, Search, and File options and omits Image.

## Changes in v3.3.35

- Update login branding and sidebar branding for the community site.
- Separate image generation and chat navigation while retaining existing features and mode switching.
- Configure the per-request image limit from 1 to 99, defaulting to 4; the UI offers click-only choices within that limit.
- Clamp API image counts above the configured maximum; omitted counts still default to 1 and invalid inputs remain errors.

## Changes in v3.3.34

- Reference image uploads are limited to PNG, JPEG/JPG, and GIF, with file-signature validation and a clear rejection reason for unsupported or invalid images.

## Changes in v3.3.33

- Text conversations remove images, data URLs, and file payloads from earlier turns before normalization and caching while preserving historical text. The current user message can still include images and files.
- Image attachments that hit the upstream file-upload limit now mark the limited account and switch accounts according to the configured maximum attempts.

## Changes in v3.3.32

- Fix conversation attachment detection for `attachment_id`, so file-upload throttling correctly marks the account and switches accounts according to the configured maximum attempt count.

## Changes in v3.3.31

- Fix image-quota recovery-time parsing when upstream messages include a Beijing-local “today / tomorrow / day after tomorrow” time. Importing the missing timezone constant prevents a `NameError` and the resulting HTTP 500.

## Changes in v3.3.30

- The Accounts page adds a “Chat / files” status column with file-upload cooldown and expected recovery time. File-upload cooldown skips the account only for conversations with attachments; ordinary chat and image generation remain available. Attachment upload throttling switches accounts up to the configured maximum attempt count.
- When upstream explicitly reports exhausted image quota and a recovery time, the account image quota is set to zero and marked limited; the existing quota recheck flow confirms recovery after the deadline.
- If file-upload throttling has no parseable recovery time, use a 15-hour first fallback and 9-hour subsequent fallback. A parseable upstream recovery time takes precedence.

## Changes in v3.3.29

- Settings → Basic configuration adds a global user-key image-policy cooldown switch, enabled by default. The violation threshold and cooldown duration remain centrally configured instead of being toggled per key.
- When disabled, violation counting and image-call blocking stop for all keys, and the violation column is hidden. When enabled, the column shows “Not violating” or “Violating”; administrators can clear a single key's violation from its status switch or clear selected keys in bulk.

## Changes in v3.3.28

- Settings → Basic configuration supports a user-key image-policy threshold and cooldown duration, defaulting to 3 confirmed violations and 10 minutes. The per-key switch defaults to off; individual and bulk controls can enable, disable, or clear it.
- Key rows display violation counts, recovery time, and recent diagnostics. Only confirmed terminal policy violations count; ordinary failures are ignored and successful images reset the count. Text chat remains available, including for keys with unlimited concurrency. Cooldown errors expose `image_policy_cooldown`, remaining wait time, and `Retry-After`; access resumes when the deadline expires.
- Policy state shares atomic quota settlement writes. Duplicate settlement cannot double-count, and old in-flight requests cannot retrigger a cleared cooldown. Management actions reuse existing response data without extra polling or unlock workers.
- Upstream image rate limits retain recovery times and trusted tool wait estimates in existing account state. Checks skip active cooldown windows and use the existing preflight after expiry, preserving temporarily limited accounts.
- Image streams close iterators and connections, bound response sending and execution, and preserve generated images and actual usage. Monitoring distinguishes response delivery, connection cleanup, and remaining image workers to help locate long-running requests.

### v3.3.27 current concurrency display

- The user-key concurrency column shows current occupancy and its limit, such as `2 / 4`, and marks a full key as `4 / 4 · 已满`. Unlimited keys display “不限”.
- Occupancy comes from the shared admission counter and includes queued, running, and pending-release slots. It is a snapshot from the current list refresh; use Refresh keys to update it. Read failures are displayed explicitly instead of reporting zero.
- The existing paginated request adds at most one primary-key batch read per page, with no extra HTTP requests, polling, background threads, or counter writes. Empty pages and pages containing only unlimited keys skip the counter query.

### v3.3.26 concurrency release fixes

- User-key concurrency cleanup now covers ordinary calls and streaming responses, including success, errors, send failures, and cancellation. Cleanup is marked complete only after release is confirmed.
- Failed releases share the bounded settlement retry worker with 1, 2, and 4 second backoff. The existing 60-second recovery schedule checks up to 128 slots owned by this instance per pass and reclaims finished requests without extra upstream API calls.
- Unavailable key state and missing keys return their own errors instead of reporting concurrency exhaustion. Slots owned by other live instances and legacy counters without request ownership are preserved to protect active requests.

### Existing management and performance improvements

- User keys have a dedicated navigation entry below accounts, with server-side pagination, filtering, quota summaries, cross-page bulk actions, TXT import/export, and in-memory ID/hash lookup indexes.
- Image scheduling reserves quota budgets before upstream calls. Key settlement uses bounded retries and instance-lease recovery; known results settle actual usage while uncertain outcomes remain reserved for review.
- Image task display updates share persistence writes while critical states remain durable. Dashboard charts load on demand, logs are cleaned in batches, attachments upload in chunks, and editable-file tasks use a bounded queue.

Settings → Settings backup supports manual configuration JSON export/import, including saved parameters, API addresses and passwords, storage targets, CPA/Sub2API connections, prompt-source switches, and group configuration. Accounts, user keys, images, attachments, tasks, logs, deployment environment variables, and the administrator login key are excluded. Export accounts and keys from their own management pages. Legacy full R2 backups and scheduled backup jobs have been removed; existing cloud archives are preserved.

**Configuration backups contain plaintext credentials; store them securely.** Import merges by ID and retains connections absent from the backup. If settings were saved but runtime refresh failed, inspect server logs and restart the service rather than importing again.

## Architecture

```mermaid
flowchart LR
  Client["Compatible API client"] --> API["/v1 compatible API"]
  User["Administrator / web user"] --> Console["Vue admin console"]
  API --> Services["Domain services"]
  Console --> AdminAPI["/api admin endpoints"]
  AdminAPI --> Services
  Services --> Scheduler["Account scheduling and proxy egress"]
  Scheduler --> Upstream["ChatGPT Web"]
  Services --> AppDB["Application Database<br/>SQLite / PostgreSQL 18"]
  Services --> Assets["Images and generated files<br/>Local / WebDAV / multiple R2 targets / CF image hosting"]
  Services --> Monitor["In-process real-time monitor"]
  Services --> Backup["Settings JSON import/export"]
```

The Application Database stores accounts, user keys, settings, call records, and metrics. Images and generated files remain in dedicated file storage. See the [storage architecture](./docs/storage-architecture.md) for ownership boundaries.

## API

All AI endpoints use a Bearer key:

```http
Authorization: Bearer <auth-key>
```

| Endpoint | Method | Description |
| :--- | :--- | :--- |
| `/v1/models` | `GET` | Returns the shared console model catalog; default chat models are `gpt-5.6` and `auto` |
| `/v1/chat/completions` | `POST` | Chat Completions entry point for text, search, and image scenarios |
| `/v1/responses` | `POST` | Responses entry point with text, search, and image tools |
| `/v1/messages` | `POST` | Anthropic Messages-compatible entry point |
| `/v1/search` | `POST` | Returns an answer, citations, and search results |
| `/v1/images/generations` | `POST` | Image generation with `n=1..4` |
| `/v1/images/edits` | `POST` | Image editing from multipart files, remote URLs, base64, data URLs, or multiple references |
| `/v1/editable-file-tasks` | `GET / POST` | Creates and queries editable PPT/PSD tasks |
| `/v1/editable-file-tasks/{task_id}` | `DELETE` | Deletes a task owned by the current key |
| `/v1/ppt/generations` | `POST` | PPT task shortcut |
| `/v1/psd/generations` | `POST` | PSD task shortcut |
| `/files/{file_path}` | `GET` | Publicly downloads a generated file from its random storage path |

Creating, querying, and deleting file tasks is isolated by API key. The `/files/...` links returned by successful tasks work like generated-image links: anyone holding the link can download the asset without authentication. Public downloads validate paths and file types and reject path traversal.

<details>
<summary>Chat Completions example</summary>

```bash
curl http://localhost:3000/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer <auth-key>" \
  -d '{"model":"gpt-5","messages":[{"role":"user","content":"Introduce this project"}],"stream":true}'
```

</details>

<details>
<summary>Image generation example</summary>

```bash
curl http://localhost:3000/v1/images/generations \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer <auth-key>" \
  -d '{"model":"gpt-image-2","prompt":"A cat floating in space, cinematic lighting","n":1,"response_format":"b64_json"}'
```

</details>

Available models depend on the upstream accounts and the current `/v1/models` response.

## Configuration

| Setting | Default | Purpose |
| :--- | :--- | :--- |
| `CHATGPT2API_AUTH_KEY` | Required | Administrator and default API key; the environment variable takes precedence over `config.json` |
| `DATABASE_URL` | SQLite | Application Database connection; defaults to `data/chatgpt2api.db` when unset |
| `CHATGPT2API_BASE_URL` | Current service URL | Public base URL used for generated image and file links |
| `CHATGPT2API_THREAD_TOKENS` | `120` | Capacity for synchronous backend worker threads; accepts any positive integer, while accounts, proxies, and upstream services retain their own limits |
| `account_processing_concurrency` | `30` | Capacity for account imports, refreshes, synchronization, and batch processing |
| `image_account_concurrency` | `1` | Per-account image concurrency, configurable from 1 to 3 |
| `image_stream_timeout_secs` | `80` | Maximum wait for the upstream image SSE/HTTP stream |
| `image_poll_timeout_secs` | `60` | Maximum wait for image result polling and parsing |
| `log_retention_hours` | `24` | Automatic call-record retention period in hours |

Other settings are managed through the console. The current backend projection is authoritative for defaults and constraints.

## Screenshots

<table width="100%">
  <tr><td width="50%"><img src="docs/images/1.png" alt="Console screenshot 1"></td><td width="50%"><img src="docs/images/2.png" alt="Console screenshot 2"></td></tr>
  <tr><td width="50%"><img src="docs/images/3.png" alt="Console screenshot 3"></td><td width="50%"><img src="docs/images/4.png" alt="Console screenshot 4"></td></tr>
  <tr><td width="50%"><img src="docs/images/5.png" alt="Console screenshot 5"></td><td width="50%"><img src="docs/images/6.png" alt="Console screenshot 6"></td></tr>
</table>

## Local Development

```bash
# Backend: Python 3.13 + uv
uv sync
uv run main.py

# Frontend: Node.js + npm
cd web-vue
npm install
npm run dev
```

The frontend development server defaults to `http://localhost:5173`, with backend requests forwarded by the Vite development proxy.

## Documentation

| Document | Scope |
| :--- | :--- |
| [Documentation index](./docs/README.md) | Entry point for current architecture and maintenance documents |
| [Deployment and operations](./docs/deployment.md) | Docker, PostgreSQL, upgrades, backups, and troubleshooting |
| [Storage architecture](./docs/storage-architecture.md) | Application Database and file-storage boundaries |
| [Console architecture](./docs/control-panel-architecture.md) | Frontend/backend responsibilities, business projections, and interaction state |
| [Image failure handling](./docs/image-failure-handling.md) | Image failure classification, retries, and account handling |
| [Upstream SSE](./docs/upstream-sse-conversation.md) | Conversation and stream-parsing boundaries |

If documentation conflicts with the implementation, the current code, tests, and public API contracts are authoritative.

## License

The current repository is distributed under the [GNU Affero General Public License v3.0](./LICENSE) (`AGPL-3.0-only`). If you modify the software and make it available over a network, you must offer the corresponding source code to users of that service as required by the license.

Code derived from [basketikun/chatgpt2api](https://github.com/basketikun/chatgpt2api) retains its original MIT copyright and license notice; see [NOTICE](./NOTICE). Versions previously released under MIT remain available under their original license.

## Project Contributors

<a href="https://github.com/haodahao11/chatgptapi/graphs/contributors">
  <img alt="ChatGPT2API Contributors" src="https://contrib.rocks/image?repo=haodahao11/chatgptapi" />
</a>

## Original Project and Contributors

This project evolved from [basketikun/chatgpt2api](https://github.com/basketikun/chatgpt2api). Thanks to the original author and all contributors:

<a href="https://github.com/basketikun/chatgpt2api/graphs/contributors">
  <img alt="Contributors" src="https://contrib.rocks/image?repo=basketikun/chatgpt2api" />
</a>

## Project Repository

- GitHub: [https://github.com/haodahao11/chatgptapi](https://github.com/haodahao11/chatgptapi)
