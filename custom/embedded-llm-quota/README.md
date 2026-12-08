# Built-in quota for OpenAI Chat Completions

The Linux binary supports weighted LLM quotas without a sidecar, Python,
or a pipeline command change. Keep the existing endpoint, model, and API key.
Set the CI environment variable `OCR_LLM_QUOTA_JSON` to a JSON object; unset
it to keep upstream behavior. The policy is read once per process. Example
with deliberately fictional limits:

```json
{
  "budget": 18,
  "window_seconds": 30,
  "concurrency": 2,
  "startup_quiet_seconds": 0,
  "tiers": [
    {"max_tokens": 4000, "units": 1},
    {"max_tokens": 8000, "units": 6},
    {"max_tokens": 16000, "units": 0}
  ],
  "context_window": 20000,
  "output_reserve": 2000,
  "output_field": "max_completion_tokens"
}
```

- Tier ceilings are inclusive. Weight zero is allowed only on the last tier
  and means one dispatch per window in a separate bucket.
- Input is estimated at four Unicode characters per token, counting text in
  all messages and excluding images. An oversized request is rejected locally.
  Set `context_window` and `output_reserve` together to check total context.
  Select `max_tokens` instead if that is the field your gateway expects.
- Budget and concurrency are shared across OpenAI Chat Completions clients in
  this process. Other protocols are unaffected. A slot stays occupied while a
  response is being read, including streams. Every retry consumes budget.
- A 429 pauses the whole process's queue for at least one window (or a longer
  valid Retry-After); a second 429 on the same request stops new dispatches in
  that process. Pre-response timeouts and 5xx use bounded retry; never retry a
  response after starting to read it. In quota mode, this replaces SDK retry
  rules. Queue time counts toward the existing request and task timeouts.
- Each OCR process has its own counter. If jobs already serialize with a
  resource group and the gateway key is exclusive to that queue, set
  `startup_quiet_seconds` to one full window so the previous process has
  time to clear. This delay applies to both `ocr llm test` and `ocr review`
  if they run as separate commands. An environment variable alone cannot
  enforce one shared budget across independent runners or other clients.
- Keep production limits in CI settings, not in this public repository.
