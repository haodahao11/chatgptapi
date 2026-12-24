# ChatGPTAPI Go

The Go rewrite of ChatGPTAPI. It provides an OpenAI-compatible API and the management console, including accounts, chat, image generation, logs, settings, user keys, and image storage.

Use `deploy/install.sh` for the Docker deployment. The installer generates an `sk-` prefixed administrator key. Runtime data stays under `data/` and is reused across image updates.

## User key quotas and request limits

Each user key can have separate chat and image quotas plus a concurrency limit. Required quota is reserved atomically before an upstream call, so concurrent requests cannot collectively exceed the remaining balance. Image requests reserve quota for the final requested image count.

The concurrency limit counts requests currently making an upstream call. Queued asynchronous image tasks do not occupy a user-key slot. A worker acquires a slot just before its upstream attempt and releases it when the task succeeds, fails, or errors.

Rate limiting is independent for each user key and follows its concurrency limit. With a limit of `N`, the token bucket has a capacity of `N` and refills at `N` tokens per second, allowing a burst of `N` requests. A limit of `0` disables both concurrency and rate limiting. Requests that exceed concurrency, quota, or rate limits are rejected before an upstream call.
