// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testQuotaPolicy(t *testing.T) quotaPolicy {
	t.Helper()
	p, err := parseQuotaPolicy(`{"budget":6,"window_seconds":1,"concurrency":1,"tiers":[{"max_tokens":5,"units":1},{"max_tokens":10,"units":5},{"max_tokens":30,"units":0}]}`)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestQuotaTierBoundaries(t *testing.T) {
	p := testQuotaPolicy(t)
	for _, tc := range []struct{ chars, units int }{{19, 1}, {20, 1}, {21, 5}, {40, 5}, {41, 0}, {120, 0}} {
		payload, _ := json.Marshal(map[string]string{"message": strings.Repeat("я", tc.chars)})
		got, _, err := p.prepare("/v1/legacy/rag/chat/completions", payload)
		if got != tc.units || err != nil {
			t.Fatalf("chars %d: units %d, err %v", tc.chars, got, err)
		}
	}
	heavy := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"абвгд"},{"type":"image_url","image_url":{"url":"` +
		strings.Repeat("x", 256) + `"}}]}]}`)
	if got, _, err := p.prepare("/v1/chat/completions", heavy); got != 1 || err != nil {
		t.Fatalf("multimodal estimate: units %d, err %v", got, err)
	}
	big, _ := json.Marshal(map[string]string{"message": strings.Repeat("a", 121)})
	if _, _, err := p.prepare("/v1/rag/chat/completions", big); err == nil || !strings.Contains(err.Error(), "413") {
		t.Fatalf("expected 413; got %v", err)
	}
}

func TestQuotaOutputReserve(t *testing.T) {
	p := testQuotaPolicy(t)
	p.ContextWindow, p.OutputReserve, p.OutputField = 20, 8, "max_tokens"
	_, body, err := p.prepare("/chat/completions", []byte(`{"messages":[{"content":"abcd"}],"max_completion_tokens":5}`))
	if err != nil || !strings.Contains(string(body), `"max_tokens":5`) || strings.Contains(string(body), "max_completion_tokens") {
		t.Fatalf("expected configured field; body %s, error %v", body, err)
	}
	big := []byte(`{"messages":[{"content":"` + strings.Repeat("x", 49) + `"}],"max_tokens":5}`)
	if _, _, err := p.prepare("/chat/completions", big); err == nil || !strings.Contains(err.Error(), "context window") {
		t.Fatalf("expected a context failure; got %v", err)
	}
	if _, err := parseQuotaPolicy(`{"budget":3}`); err == nil {
		t.Fatal("invalid configuration must fail closed")
	}
}

func TestQuotaWaitAndCancel(t *testing.T) {
	q := newProcessQuota(testQuotaPolicy(t))
	q.window = 35 * time.Millisecond
	if err := q.acquire(context.Background(), 5); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	if err := q.acquire(ctx, 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected cancellation while slot in use; got %v", err)
	}
	q.release()
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	start := time.Now()
	if err := q.acquire(ctx2, 5); err != nil {
		t.Fatal(err)
	}
	defer q.release()
	if time.Since(start) < 15*time.Millisecond {
		t.Fatal("weighted window not enforced")
	}
}

func TestQuotaRepeated429StopsProcess(t *testing.T) {
	var seen atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Add(1)
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(429)
	}))
	defer srv.Close()
	q := newProcessQuota(testQuotaPolicy(t))
	q.window = 30 * time.Millisecond
	client := &http.Client{Timeout: time.Second, Transport: &quotaTransport{base: srv.Client().Transport, lim: q}}
	body := `{"messages":[{"content":"hey"}]}`
	start := time.Now()
	resp, err := client.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 429 || seen.Load() != 2 || time.Since(start) < 25*time.Millisecond {
		t.Fatalf("wanted exactly one delayed retry: status=%d requests=%d", resp.StatusCode, seen.Load())
	}
	if _, err := client.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(body)); err == nil || seen.Load() != 2 {
		t.Fatalf("expected latched stop, got error %v and %d requests", err, seen.Load())
	}
}

func TestQuotaSDKIntegration(t *testing.T) {
	t.Setenv(quotaEnv, `{"budget":4,"window_seconds":1,"concurrency":1,"tiers":[{"max_tokens":40,"units":1}],"context_window":50,"output_reserve":10,"output_field":"max_tokens"}`)
	var attempts atomic.Int32
	var output atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var data struct {
			MaxTokens int32 `json:"max_tokens"`
		}
		_ = json.Unmarshal(raw, &data)
		output.Store(data.MaxTokens)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"test","object":"chat.completion","created":1,"model":"test-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	c := NewOpenAIClient(ClientConfig{URL: srv.URL + "/v1", APIKey: "test-key", Model: "test-model", Timeout: time.Second})
	if _, err := c.CompletionsWithCtx(context.Background(), ChatRequest{Messages: []Message{{Role:"user", Content:"hello"}}}); err != nil {
		t.Fatal(err)
	}
	if attempts.Load() != 1 || output.Load() != 10 {
		t.Fatalf("transport hook did not reserve output: attempts=%d max_tokens=%d", attempts.Load(), output.Load())
	}
	_, err := c.CompletionsWithCtx(context.Background(), ChatRequest{Messages: []Message{{Role:"user", Content:strings.Repeat("a", 170)}}})
	if err == nil || !strings.Contains(err.Error(), "413") || attempts.Load() != 1 {
		t.Fatalf("oversize request reached SDK transport or failed unexpectedly: %v", err)
	}
}
