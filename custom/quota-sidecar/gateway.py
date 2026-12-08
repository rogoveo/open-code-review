"""Small quota proxy for OpenAI-compatible chat endpoints (Python 3.11+)."""
import argparse
import http.client
import json
import math
import os
import threading
import time
from datetime import datetime, timezone
from email.utils import parsedate_to_datetime
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlsplit


class PolicyError(ValueError):
    def __init__(self, status, message):
        super().__init__(message)
        self.status = status


def text_chars(content):
    if isinstance(content, str):
        return len(content)
    if isinstance(content, list):
        return sum(len(x["text"]) for x in content if isinstance(x, dict)
                   and x.get("type") in ("text", "input_text", "output_text")
                   and isinstance(x.get("text"), str))
    return 0


def estimate(data, field):
    if field == "messages" or field == "messages_or_message" and "messages" in data:
        messages = data.get("messages")
        if not isinstance(messages, list) or not all(isinstance(m, dict) for m in messages):
            raise PolicyError(400, "messages must be an array of objects")
        chars = 0
        for message in messages:
            for key, value in message.items():
                if key == "content":
                    chars += text_chars(value)
                elif isinstance(value, str):
                    chars += len(value)
                elif key in ("tool_calls", "function_call") and value is not None:
                    chars += len(json.dumps(value, ensure_ascii=False, separators=(",", ":")))
    else:
        if not isinstance(data.get("message"), str):
            raise PolicyError(400, "message must be a string")
        chars = len(data["message"])
    return (chars + 3) // 4


def classify(data, field, p):
    tokens = estimate(data, field)
    work = next((weight for ceiling, weight in p["tiers"] if tokens <= ceiling), False)
    if work is False:
        raise PolicyError(413, "estimated input exceeds gateway maximum")
    cfg = p.get("contexts", {}).get(data.get("model", ""))
    if cfg:
        keys = [k for k in ("max_tokens", "max_completion_tokens") if k in data]
        if len(keys) > 1:
            raise PolicyError(400, "specify only one output token limit")
        key = keys[0] if keys else cfg["output_field"]
        output = data.get(key, cfg["default_output"])
        if type(output) is not int or output < 1:
            raise PolicyError(400, "output token limit must be a positive integer")
        if tokens + output > cfg["window"]:
            raise PolicyError(413, "estimated input plus output exceeds context window")
        data[key] = output
    return work


class Quota:
    """One conservative shared bucket. None denotes the independent large tier."""
    def __init__(self, budget, window, concurrency):
        self.budget, self.window, self.concurrency = budget, window, concurrency
        self.cv = threading.Condition()
        self.spent = self.active = 0
        self.last = self.large_until = self.blocked_until = 0.0
        self.generation = 0

    def acquire(self, weight, timeout, generation):
        deadline = time.monotonic() + timeout
        with self.cv:
            while True:
                now = time.monotonic()
                if generation != self.generation:
                    raise PolicyError(503, "gateway stopped this request series")
                if now >= self.last + self.window:
                    self.spent = 0
                until = max(self.blocked_until, self.large_until if weight is None else 0)
                if weight is not None and self.spent + weight > self.budget:
                    self.blocked_until = max(self.blocked_until, self.last + self.window)
                    until = max(until, self.blocked_until)
                if now >= until and self.active < self.concurrency:
                    self.active += 1
                    if weight is None:
                        self.large_until = now + self.window
                    else:
                        self.spent += weight
                        self.last = now
                    return
                remaining = deadline - now
                if remaining <= 0:
                    raise PolicyError(503, "gateway queue wait exceeded")
                self.cv.wait(min(remaining, until - now) if until > now else remaining)

    def pause(self, cooldown, stop=False):
        with self.cv:
            if cooldown:
                self.blocked_until = max(self.blocked_until, time.monotonic() + cooldown)
            if stop:
                self.generation += 1
            self.cv.notify_all()

    def done(self):
        with self.cv:
            self.active -= 1
            self.cv.notify_all()


def retry_delay(value, minimum):
    if value:
        try:
            delay = int(value)
            if delay >= 0:
                return max(minimum, min(delay, 10**15))
        except (ValueError, OverflowError):
            try:
                delay = (parsedate_to_datetime(value) - datetime.now(timezone.utc)).total_seconds()
                return max(minimum, delay)
            except (TypeError, ValueError, OverflowError):
                pass
    return minimum


def validate(p):
    def positive(value):
        return type(value) is int and value > 0

    if not all(positive(p[key]) for key in ("budget", "concurrency", "window_seconds")):
        raise ValueError("budget, concurrency and window must be positive integers")
    previous = 0
    if not p["tiers"]:
        raise ValueError("at least one tier is required")
    for ceiling, weight in p["tiers"]:
        if not positive(ceiling) or ceiling <= previous:
            raise ValueError("tier ceilings must be strictly increasing")
        if weight is not None and (not positive(weight) or weight > p["budget"]):
            raise ValueError("tier weight must be positive and fit the budget")
        previous = ceiling
    supported = {"messages", "message", "messages_or_message"}
    if not p["routes"] or any(not k.startswith("/") or "?" in k or "#" in k or "\\" in k
                              or v not in supported for k, v in p["routes"].items()):
        raise ValueError("routes must be absolute paths with a supported input field")
    for cfg in p.get("contexts", {}).values():
        if not positive(cfg["window"]) or not positive(cfg["default_output"]) or cfg["default_output"] >= cfg["window"] or cfg["output_field"] not in ("max_tokens", "max_completion_tokens"):
            raise ValueError("invalid context settings")
    return p


class Gateway(ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self, address, upstream, policy, *, quota=None):
        self.upstream = urlsplit(upstream)
        if self.upstream.scheme not in ("http", "https") or not self.upstream.hostname or self.upstream.username is not None or self.upstream.query or self.upstream.fragment:
            raise ValueError("invalid upstream base URL")
        self.policy = validate(policy)
        self.quota = quota or Quota(policy["budget"], policy["window_seconds"], policy["concurrency"])
        self.waiting = threading.BoundedSemaphore(policy["concurrency"] + 32)
        super().__init__(address, Handler)

    def process_request(self, request, address):
        if not self.waiting.acquire(blocking=False):
            self.shutdown_request(request)
            return
        try:
            super().process_request(request, address)
        except BaseException:
            self.waiting.release()
            raise

    def process_request_thread(self, request, address):
        try:
            super().process_request_thread(request, address)
        finally:
            self.waiting.release()


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def setup(self):
        self.request.settimeout(180)
        super().setup()

    def log_message(self, *_):
        # Do not log endpoints, keys, or payloads.
        pass

    def error(self, status, message):
        body = json.dumps({"error": {"message": message}}).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Connection", "close")
        self.close_connection = True
        self.end_headers()
        self.wfile.write(body)

    def do_POST(self):
        try:
            self.proxy_post()
        except PolicyError as exc:
            self.error(exc.status, str(exc))
        except (BrokenPipeError, ConnectionResetError, TimeoutError):
            self.close_connection = True

    def proxy_post(self):
        p, quota, upstream = self.server.policy, self.server.quota, self.server.upstream
        path = self.path
        if path.startswith("/v1/"):
            path = path[3:]
        if path not in p["routes"]:
            raise PolicyError(404, "unsupported gateway route")
        if self.headers.get("Transfer-Encoding"):
            raise PolicyError(400, "request requires Content-Length")
        try:
            length = int(self.headers.get("Content-Length", "0"))
        except ValueError:
            raise PolicyError(400, "invalid Content-Length")
        if not 0 < length <= 4 * 1024 * 1024:
            raise PolicyError(413, "invalid or oversized request body")
        try:
            data = json.loads(self.rfile.read(length))
            if not isinstance(data, dict) or not isinstance(data.get("model", ""), str):
                raise ValueError
        except (ValueError, RecursionError):
            raise PolicyError(400, "expected a JSON object with a string model")
        weight = classify(data, p["routes"][path], p)
        payload = json.dumps(data, ensure_ascii=True).encode()
        headers = {"Content-Type": "application/json", "Accept-Encoding": "identity"}
        for name in ("Authorization", "Accept"):
            if self.headers.get(name):
                headers[name] = self.headers[name]
        conn_type = http.client.HTTPSConnection if upstream.scheme == "https" else http.client.HTTPConnection
        count429 = 0
        with quota.cv:
            generation = quota.generation
        for attempt in range(3):
            quota.acquire(weight, p.get("queue_seconds", 180), generation)
            con = conn_type(upstream.hostname, upstream.port, timeout=p.get("upstream_timeout", 120))
            pause = 0
            try:
                try:
                    con.request("POST", upstream.path.rstrip("/") + path, payload, headers)
                    response = con.getresponse()
                except (OSError, http.client.HTTPException):
                    if attempt == 2 or count429:
                        raise PolicyError(502, "upstream failed before response headers")
                    pause = 2 ** attempt
                else:
                    if response.status == 429:
                        count429 += 1
                        cooldown = retry_delay(response.getheader("Retry-After"), p["window_seconds"])
                        quota.pause(cooldown, stop=count429 == 2)
                        if count429 == 2 or attempt == 2:
                            return self.forward(response, cooldown)
                    elif 500 <= response.status < 600 and attempt < 2 and not count429:
                        pause = 2 ** attempt
                    else:
                        return self.forward(response)
            finally:
                con.close()
                quota.done()
            if pause:
                time.sleep(pause)

    def forward(self, response, cooldown=0):
        self.send_response(response.status)
        for header in ("Content-Type", "Content-Encoding", "Content-Length"):
            if response.getheader(header):
                self.send_header(header, response.getheader(header))
        retry = str(math.ceil(cooldown)) if cooldown else response.getheader("Retry-After")
        if retry:
            self.send_header("Retry-After", retry)
        chunked = not response.getheader("Content-Length") and response.status not in (204, 304)
        if chunked:
            self.send_header("Transfer-Encoding", "chunked")
        self.send_header("Connection", "close")
        self.end_headers()
        self.close_connection = True
        try:
            while chunk := response.read1(65536):
                if chunked:
                    self.wfile.write(f"{len(chunk):x}\r\n".encode() + chunk + b"\r\n")
                else:
                    self.wfile.write(chunk)
                self.wfile.flush()
            if chunked:
                self.wfile.write(b"0\r\n\r\n")
        except (OSError, http.client.HTTPException):
            # Headers or partial stream have already been exposed: never retry.
            self.close_connection = True


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--policy", required=True)
    parser.add_argument("--listen", default="127.0.0.1")
    parser.add_argument("--port", type=int, default=8787)
    args = parser.parse_args()
    with open(args.policy, encoding="utf-8") as file:
        policy = json.load(file)
    upstream = os.environ.get("OCR_QUOTA_UPSTREAM") or policy.get("upstream")
    if not upstream:
        parser.error("set OCR_QUOTA_UPSTREAM or an upstream in the policy")
    with Gateway((args.listen, args.port), upstream, policy) as server:
        server.serve_forever()


if __name__ == "__main__":
    main()
