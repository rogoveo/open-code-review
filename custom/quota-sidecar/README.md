# Weighted quota for an OpenAI-compatible provider

This optional, standard-library Python sidecar uses OCR's existing custom-provider URL. No upstream files, prompts or workflow definitions need to change.

Run Python 3.11+ with a policy file and a fixed upstream API root:

    OCR_QUOTA_UPSTREAM=https://gateway.example/v1 python3 gateway.py --policy policy.json

Example policy (illustrative values, not production settings):

    {
      "budget": 20,
      "window_seconds": 30,
      "concurrency": 2,
      "tiers": [[4000, 1], [8000, 5], [16000, null]],
      "routes": {"/chat/completions": "messages"},
      "contexts": {"example-model": {"window": 16384, "default_output": 1024, "output_field": "max_tokens"}}
    }

The policy uses ascending inclusive input ceilings and a Unicode text-length estimate (four characters per token). Requests larger than the largest tier return 413. A null weight has its own one-request-per-window quota. The regular bucket resets after a full idle window; when the next request does not fit, the proxy pauses admission to let that window elapse. A 429 pauses shared admissions (respecting a longer Retry-After) and allows one retry; a second 429 stops queued work in the current series. The maximum is three attempts total, including transient retries; every dispatch counts, and a response is never retried once forwarded. The context check uses the same estimate, not the model tokenizer.

Point OCR at the loopback proxy or your secured internal deployment using the provider base URL:

    ocr config set provider quota-proxy
    ocr config set custom_providers.quota-proxy.protocol openai
    ocr config set custom_providers.quota-proxy.url http://127.0.0.1:8787/v1
    ocr config set custom_providers.quota-proxy.model '<model-id>'

Supply credentials using OCR's normal secret mechanism; Authorization is forwarded only to the fixed upstream. This sidecar only accepts configured POST routes and does not implement model discovery. Set the model explicitly. Do not expose the unauthenticated listener publicly; use loopback or put it behind authenticated internal ingress with TLS. Retry behavior here applies to each incoming request; avoid separately retrying a failed review automatically.

Run exactly one shared proxy instance for all workers sharing the quota. It conservatively pools all keys and models routed through that instance. It cannot observe direct requests or traffic routed through other instances, and its accounting resets on restart. If the gateway has been used recently, wait one full window before admitting traffic after a restart. Choose a client request timeout sufficient for queueing, retries and streaming. Keep real policies and credentials out of the public branch.

Keep the fork's main free of local changes and sync it from upstream. Use a separate checkout for this sidecar so OCR can run from a clean upstream release. If you also want to update the base of this branch, merge the synced main into custom/quota-sidecar; do not merge the sidecar branch into main. Run the tests after each update:

    python3 -m unittest -v
