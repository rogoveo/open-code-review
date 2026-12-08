import http.client
import json
import threading
import time
import unittest
from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

from gateway import Gateway, PolicyError, Quota, classify, estimate, retry_delay


def policy():
    return dict(budget=12, window_seconds=1, concurrency=2,
                tiers=[[5, 1], [10, 5], [30, None]],
                routes={"/chat/completions": "messages",
                        "/rag/chat/completions": "messages_or_message",
                        "/legacy/rag/chat/completions": "message"})


@contextmanager
def serve(server):
    thread = threading.Thread(target=server.serve_forever, kwargs={"poll_interval": .01}, daemon=True)
    thread.start()
    try:
        yield server.server_port
    finally:
        server.shutdown()
        thread.join()
        server.server_close()


class Tests(unittest.TestCase):
    def test_tiers_unicode_and_images(self):
        for size, expected in ((19, 1), (20, 1), (21, 5), (40, 5), (41, None), (120, None)):
            self.assertEqual(classify({"message": "я" * size}, "message", policy()), expected)
        with self.assertRaises(PolicyError) as raised:
            classify({"message": "a" * 121}, "message", policy())
        self.assertEqual(raised.exception.status, 413)
        self.assertEqual(estimate({"messages": [{"role": "user", "content": [
            {"type": "text", "text": "абвгд"}, {"type": "image_url", "image_url": {"url": "x" * 999}}
        ]}]}, "messages"), 3)
        self.assertEqual(estimate({"messages": [{"content": "abcd"}], "message": "x"*100},
                                  "messages_or_message"), 1)

    def test_context_output_reserve(self):
        p = policy()
        p["contexts"] = {"test": {"window": 20, "default_output": 8, "output_field": "max_tokens"}}
        payload = {"model": "test", "message": "a" * 48}
        classify(payload, "message", p)
        self.assertEqual(payload["max_tokens"], 8)
        payload["message"] += "a"
        with self.assertRaisesRegex(PolicyError, "context"):
            classify(payload, "message", p)

    def test_budget_and_independent_large_lane(self):
        q = Quota(6, .05, 2)
        q.acquire(5, 0, 0)
        q.acquire(None, 0, 0)
        q.done()
        q.done()
        with self.assertRaises(PolicyError):
            q.acquire(5, 0, 0)
        with self.assertRaises(PolicyError):
            q.acquire(None, 0, 0)
        start = time.monotonic()
        q.acquire(5, .2, 0)
        self.assertGreaterEqual(time.monotonic() - start, .035)
        q.done()
        q.acquire(None, 0, 0)
        q.done()

    def test_shared_pause_and_cancel(self):
        q = Quota(10, .03, 1)
        q.acquire(1, 0, 0)
        with self.assertRaises(PolicyError):
            q.acquire(1, 0, 0)
        q.pause(.04, stop=True)
        q.done()
        with self.assertRaisesRegex(PolicyError, "stopped"):
            q.acquire(1, 1, 0)
        with self.assertRaises(PolicyError):
            q.acquire(1, 0, 1)
        q.acquire(1, .2, 1)
        q.done()
        self.assertEqual(retry_delay("2", 60), 60)
        self.assertEqual(retry_delay("90", 60), 90)

    def test_http_retry_stream_and_local_reject(self):
        calls = []

        class FakeUpstream(BaseHTTPRequestHandler):
            def log_message(self, *_):
                pass

            def do_POST(self):
                body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                calls.append((time.monotonic(), self.path, self.headers["Authorization"], body))
                if len(calls) == 1:
                    self.send_response(429)
                    self.send_header("Retry-After", "0")
                    self.end_headers()
                else:
                    self.send_response(200)
                    self.send_header("Content-Type", "text/event-stream")
                    self.end_headers()
                    self.wfile.write(b"data: hello\n\ndata: [DONE]\n\n")

        with serve(ThreadingHTTPServer(("127.0.0.1", 0), FakeUpstream)) as port:
            with serve(Gateway(("127.0.0.1", 0), f"http://127.0.0.1:{port}/api/v1", policy())) as proxy:
                client = http.client.HTTPConnection("127.0.0.1", proxy, timeout=4)
                def post(text):
                    client.request("POST", "/v1/chat/completions",
                                   json.dumps({"messages": [{"content": text}]}),
                                   {"Authorization": "Bearer test-only"})
                    response = client.getresponse()
                    return response.status, response.read()
                self.assertEqual(post("x" * 121)[0], 413)
                self.assertEqual(calls, [])
                status, body = post("hello")
                self.assertEqual(status, 200)
                self.assertEqual(body, b"data: hello\n\ndata: [DONE]\n\n")
                self.assertEqual(len(calls), 2)
                self.assertGreaterEqual(calls[1][0] - calls[0][0], .99)
                self.assertEqual(calls[0][1:3], ("/api/v1/chat/completions", "Bearer test-only"))
                client.close()


if __name__ == "__main__":
    unittest.main()
