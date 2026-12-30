# ChatGPTAPI Go

Current release **v3.3.89**. This release improves image-quota scheduling, image-edit memory use, and public API error handling.

## 3.3.89 release notes

- Put accounts on cooldown when known image quota reaches zero. Unknown-quota accounts remain eligible until upstream exhaustion is confirmed, then wait for recovery synchronization.
- Stream image-edit inputs to temporary files to reduce in-memory copies. JSON image edits accept public HTTPS image URLs, while image files use multipart uploads.
- Record generated images whose response delivery failed separately from upstream generation failures, excluding them from failure statistics and the success-rate denominator.
- Return a concise public message when every CF image-host upload endpoint fails while retaining detailed internal diagnostics.
- Restrict forwarded upstream response headers and remove the upstream account email from search API responses.

## 3.3.88 release notes

- Sort the account list by group priority, import time within each group, and stable identifiers to match dispatch order.
- Handle SQLite numeric boolean values for image-quota state so unknown-quota accounts are not incorrectly excluded.

## 3.3.87 release notes

- Show active image tasks, active image-response processing, and both queue lengths separately on the dashboard.
- Move the success-rate card into the account overview row and display seven cards in each overview row.
- Add image-task and image-response concurrency and queue counts to live monitoring.

## 3.3.86 release notes

This release adds independent concurrency and queue settings for image-response processing, defaulting to 16 processors and 256 queued items. Upstream image responses are spooled to temporary files before bounded parsing and storage to reduce peak memory use. The image-task worker limit is now 256, and requests wait for task-queue capacity with client cancellation supported. Known image quota reaching zero now places the account on cooldown until recovery synchronization. Unknown-quota accounts remain eligible under their per-account concurrency slots and are limited only after upstream exhaustion is confirmed.

- Add independent image-response processing concurrency and queue settings, defaulting to 16 and 256.
- Spool upstream image responses to temporary files before bounded parsing and storage, then clean them up on success or failure.
- Raise the configurable image-task worker range to 1–256. Requests wait for queue capacity and stop waiting when the client cancels.
- Mark accounts as limited when known image quota reaches zero, preserve the recovery time, and make them eligible again after synchronization confirms quota is available.
- Keep unknown-quota accounts in candidate scheduling under their account concurrency limits. Mark them exhausted only after upstream confirmation.

## 3.3.82 release notes

- Studio and API image requests allocate account concurrency slots in account order. When an account is full, scheduling checks later candidates and retries in order after a slot is released.
- Chat and image API requests enforce user-key concurrency limits at admission and reject excess requests immediately instead of queueing them. Occupancy is released when a request completes or is canceled.
- API account failover acquires a slot for the new account and releases it on failure or completion.


## 3.3.85 release notes

- Fix pointer usage in image API response encoding to restore Go verification and Docker image publishing.

## 3.3.84 release notes

- Fix pointer usage in image API response encoding to restore Go verification and Docker image publishing.

## 3.3.83 release notes

- Normalize image counts consistently for streaming and non-streaming requests. The configured maximum now applies to scheduling, result processing, and quota settlement.
- Allocate multi-image Studio and API requests by each account's remaining image quota and available concurrency slots. Compatible API requests use the allocated count, and partial completion continues with later accounts.
- Release compatible API account concurrency slots as soon as the upstream response body is fully read, while keeping quota reservations until delivery succeeds or the request rolls back.
- Remove the text-request rotation offset and use the same group priority, account import time, and row order for candidate selection.


## 3.3.80 release notes

- Fix incorrect Go module import paths in the image API so CI verification and Docker image builds can run.

## 3.3.79 release notes

- Align Studio and API image scheduling by group priority and account import order. When an account is at its concurrency limit, wait for a slot and recheck from the highest-priority account.
- Reserve concurrency slots and image quota per image in multi-image requests. Release each slot as soon as its image finishes and settle quota after successful delivery.
- Keep in-flight concurrency counters through account deletion or token rotation, preventing overlapping old and new counters from exceeding the actual limit. Reclaim idle counters afterward.
- Accumulate the API multi-image account-attempt budget across images. A full concurrency limit is not recorded as an upstream failure or an account failure.
- Preserve existing account rate-limit state handling for HTTP 429, exhausted quotas, and recovery synchronization. Release reservations for failed or undelivered images.
- Fix Turnstile VM nested asynchronous queue frame restoration order.

## 3.3.77 release notes

- Reclaim image-quota budget records for deleted and token-rotated accounts after active reservations settle.
- Clean up expired OAuth sessions and account-operation progress on startup and during periodic maintenance.
- Create candidate-account HTTP clients on demand to reduce resources for accounts that are not attempted.
- Replay image-edit request bodies from temporary files instead of loading the complete body into memory again.
- Aggregate dashboard account statistics incrementally to reduce transient memory use for large account pools.

The Go rewrite of ChatGPTAPI. It provides an OpenAI-compatible API and the management console, including accounts, chat, image generation, logs, settings, user keys, and image storage.

Reference images support up to 10 images per request, with a 10 MB per-image limit and a 100 MB combined image limit. Chat file attachments are limited to 10 MB per file. Oversized image and file inputs are rejected before full decoding or parsing.

Use `deploy/install.sh` for the Docker deployment. The installer generates an administrator key and sets the `data/` owner to the container user `chatgptapi` (UID `100`, GID `101`) so SQLite can create and write its database. Runtime data stays under `data/` and is reused across image updates.

The installer runs interactively by default. It asks for the deployment directory, Web/API port, thread pool capacity, and administrator key. Leave the key empty to generate a random key. One-click console updates are enabled by default. The installer detects existing Go data, old `docker run` containers, and the Docker socket GID, then configures the update integration. Switching an old `docker run` container to Compose requires confirmation and preserves `data/`.

Non-interactive installation:

```bash
curl -fsSL https://raw.githubusercontent.com/haodahao11/chatgptapi/main/deploy/install.sh | sudo NON_INTERACTIVE=1 INSTALL_DIR=/opt/chatgpt2api bash
```

Automated installation that also permits replacing a same-name manual container:

```bash
curl -fsSL https://raw.githubusercontent.com/haodahao11/chatgptapi/main/deploy/install.sh | sudo bash -s -- --yes
```

Useful flags include `--install-dir`, `--port`, `--thread-tokens`, `--auth-key`, `--image`, `--branch`, and `--disable-update`. Run with `--help` for the full list.

## v3.3.76 Release notes

- Fixed numeric `image_quota_unknown` values written by SQLite being misread as unknown by Go, so known image quotas remain visible after settlement.
- Boolean, numeric, and string account state values are parsed consistently for quota display and scheduling.

## v3.3.75 Release notes

- Fixed known image quotas being shown as unknown after successful settlement. Quota is reduced by the actual number of returned images and displays `0` when exhausted.
- Successful quota settlement no longer rewrites account status, rate-limit reason, cooldown, or restore time.
- Legacy account records with a positive quota but no quota-state field are treated as known for scheduling and settlement.

## v3.3.74 Release notes

- Added source-address-based failure throttling to console login and API-key authentication.
- Requests receive a clear busy response and retry delay when the concurrency queue is full. Client cancellations remain cancellations.
- Image quota settlement preserves rate-limit state during an active recovery period and treats unrelated rate-limit markers as unknown quota state.
- Reordered the basic settings fields for per-request image count and image task queue capacity.

## v3.3.73 Release notes

- Fixed image account quotas showing unknown after local settlement reaches zero. Remaining quota is reduced by the number of successfully returned images for account selection and scheduling.
- Recognize legacy estimated-empty markers and clear them after manual or scheduled synchronization, using the upstream quota as the authoritative value.
- Added image task Worker concurrency and queue capacity fields to basic settings, with defaults of 16/256 and ranges of 1–64 and 1–1024.
- Task capacity settings apply dynamically. Reducing capacity preserves running and accepted tasks, while new tasks are rejected once capacity is reached.

## v3.3.72 Release notes

- Image accounts use atomic in-process quota reservations. Successful image results settle quota with success counters in one database update, while failures release reservations.
- Console and API chat recognize account authentication, rate-limit, conversation-quota, and file-upload-quota failures and switch accounts within the configured maximum attempt count. Ordinary invalid requests return immediately.
- Attachment upload and ingestion failures retain bounded upstream error details for classification.
- ChatGPT-backed chat buffers SSE output until completion, allowing account failover for errors inside the stream. This delays the first response byte.

## v3.3.71 Release notes

- Client-canceled requests remain in the total request count but are excluded from failures and the success-rate denominator.
- Fixed overview and trend failure aggregation so client cancellations do not lower the success rate.

## v3.3.70 Release notes

- Account inspection, synchronization, imports, and management operations are processed in batches to reduce database and upstream request pressure with large account pools.
- JSON imports finish all save batches before unified quota synchronization begins. The progress drawer shows saved, pending, synchronized, and failed counts.
- Account lists show older accounts first. Image generation follows group priority and prefers older accounts within that order.

## v3.3.69 Release notes

- Chat Completions, Responses, Messages, image generation and editing, and image generation through chat validate models against the system catalog. Unsupported models are rejected, and saving model settings refreshes the validation cache immediately.
- Streaming chat is charged after complete delivery and records content-policy violations for User Key cooldown. Image streams are charged only for images returned, and failed or empty results release the reservation.

## Batch account import and quota synchronization

Account management supports batch import from plain JSON, full backups, Session, CPA, and Sub2API. The console automatically splits submissions into batches of at most 100 accounts and 4 MiB of request JSON. Plain JSON imports finish all save batches before starting quota synchronization and show both stages in the progress drawer. The server accepts management JSON bodies up to 32 MiB and returns HTTP 413 with a batching hint when the limit is exceeded. Account lists sort oldest first, and account selection follows group priority while preferring older accounts.

Import records can store Access Token, Refresh Token, and ID Token at the root or inside `credentials`, `credential`, `tokens`, or `auth`. Imports can target an account group, with `__ungrouped__` representing the ungrouped state. Re-importing updates fields supplied by the new record while preserving existing quota, status, and runtime diagnostics.

Account synchronization and quota refresh validate the request before contacting upstream services. Quota parsing supports `image_gen`, `image_generation`, `image`, and `images`, numeric or string remaining values, and multiple reset-time field names.

## One-click console updates

When a new version is available, an administrator can click **Update now** in the version dialog. The service starts a one-shot helper container that runs `docker compose pull && docker compose up -d`. The helper is outside the Compose service set, so recreating the main container does not interrupt the update. The first task event is shown immediately, closing the drawer only hides it while the update continues in the background, and the console reloads automatically after the new version starts. If rebuilding fails, the helper attempts to restore the image that was running before the update and reports the rollback result.

This feature requires the main container to mount `/var/run/docker.sock` and the deployment directory. `deploy/install.sh` detects the Docker socket GID and records the actual deployment directory in `.env`; the default is `/opt/chatgpt2api`. For a custom directory, run the installer with the real path, for example:

```bash
curl -fsSL https://raw.githubusercontent.com/haodahao11/chatgptapi/main/deploy/install.sh | sudo INSTALL_DIR=/opt/chatgpt2api bash
```

The `v3.3.45` Compose configuration does not include the Docker socket and deployment directory mounts. Run the installer once to bootstrap `v3.3.46`; existing `.env` and `data/` are preserved. Later releases can then be updated directly from the console.

Mounting the Docker socket grants the container elevated host privileges. Protect the administrator key and set `CHATGPT2API_UPDATE_ENABLED=false` to disable the one-click update endpoint.

## Upstream requests and account switching

Text conversations switch accounts according to `image_max_account_attempts` and are not disabled by the image retry switch `image_account_retry_enabled`. Image requests use both settings. A client-canceled request stops retries and is recorded as a client cancellation instead of an upstream account failure.

If the log shows `ChatGPT 首页预热失败：HTTP 403` with `egress_mode=direct`, the direct egress path is being rejected by Cloudflare. Configure a working proxy for the account or account group and retry. This is normally not an account quota issue.

## Call log failure semantics

Call logs follow the Python project's `call_outcome` rules so official limits and policy text are not counted as account or upstream failures:

| `outcome` | Trigger | Display | Failure |
| --- | --- | --- | --- |
| `success` | Completed normally | Success | No |
| `partial_success` | Some requested images were generated | Partial success | No |
| `text_review` | HTTP 400 or content policy, moderation, invalid input, text reply, or unsupported model | Text | No |
| `rate_limited` | HTTP 429 or image quota, account rate limit, or file-upload throttle | Rate limited | No |
| `failed` | Auth failure, network error, timeout, upstream 5xx, download or storage failure | Failed | Yes |
| `client_canceled` | Client or proxy canceled the request (HTTP 499 in logs) | Client canceled | No |

Normal assistant text and policy explanations are logged as text responses; image policy replies use `text_review`, and image quota exhaustion uses `rate_limited`.

## Log detail step timings

Image call details store step timings, stage events, and step states per image slot and account attempt, including multi-image requests and account switches. All step breakdowns are collapsed by default and can be expanded manually. The execution column and detail fields show the user-key name or masked prefix, including older logs that stored only a key ID.

## Runtime environment monitoring

The dashboard runtime card is sampled by the service. Docker and Linux report cgroup memory and CPU limits when available, together with the distribution, kernel, architecture, system memory, process memory, process CPU, data-disk usage, and NIC throughput. Windows uses system APIs for working-set memory, process CPU, and active network interfaces. Process CPU and network throughput require two samples, so these fields initially show an empty baseline.

## User key model catalog access

A valid administrator key or user key can call `GET /api/model-catalog` so the user workspace can load available chat and image models. Model management, system settings, account management, and other administrator endpoints still require the administrator key. An authenticated regular user receives HTTP 403 on administrator endpoints, while an unauthenticated request receives HTTP 401.

## User key quotas and request limits

The user-key concurrency column shows current-instance usage and the configured limit, such as `0 / 4`. A full limit is highlighted, and unlimited keys display “不限”. Usage is read from existing runtime counters when the list loads or refreshes, without additional persistence or background sampling.

Each user key can have separate chat and image quotas plus a concurrency limit. Required quota is reserved atomically before an upstream call, so concurrent requests cannot collectively exceed the remaining balance. Chat usage is charged after a complete successful response is written. Image usage is charged by the number of images actually returned. Upstream failures, empty image results, and response write failures release the reservation. The console displays only the remaining balance, with active reservations included in its calculation.

On service startup, requests marked as delivered are settled and other unfinished reservations are released. A persisted image task that had not been retrieved before restart releases its reservation and can be retrieved without a charge.

The concurrency limit counts requests currently making an upstream call. Queued asynchronous image tasks do not occupy a user-key slot. A worker acquires a slot just before its upstream attempt and releases it when the task succeeds, fails, or errors.

Rate limiting is independent for each user key and follows its concurrency limit. With a limit of `N`, the token bucket has a capacity of `N` and refills at `N` tokens per second, allowing a burst of `N` requests. A limit of `0` disables both concurrency and rate limiting. Requests that exceed concurrency, quota, or rate limits are rejected before an upstream call.
