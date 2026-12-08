// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const quotaEnv = "OCR_LLM_QUOTA_JSON"

type quotaTier struct {
	MaxTokens int `json:"max_tokens"`
	Units     int `json:"units"` // 0 uses a separate one-per-window bucket
}

type quotaPolicy struct {
	Budget         int         `json:"budget"`
	WindowSeconds  int         `json:"window_seconds"`
	Concurrency    int         `json:"concurrency"`
	StartupSeconds int         `json:"startup_quiet_seconds"`
	Tiers          []quotaTier `json:"tiers"`
	ContextWindow  int         `json:"context_window"`
	OutputReserve  int         `json:"output_reserve"`
	OutputField    string      `json:"output_field"`
}

type processQuota struct {
	policy quotaPolicy
	window time.Duration
	mu     sync.Mutex
	wait   chan struct{}
	active int
	spent  int
	last   time.Time
	heavy  time.Time
	block  time.Time
	stop   bool
}

var sharedQuota struct {
	sync.Once
	lim *processQuota
	err error
}

// installQuota is used only by the OpenAI Chat Completions adapter.
func installQuota(c *http.Client) bool {
	raw, configured := os.LookupEnv(quotaEnv)
	if !configured || strings.TrimSpace(raw) == "" {
		return false
	}
	sharedQuota.Do(func() {
		var p quotaPolicy
		p, sharedQuota.err = parseQuotaPolicy(raw)
		if sharedQuota.err == nil {
			sharedQuota.lim = newProcessQuota(p)
		}
	})
	base := c.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	c.Transport = &quotaTransport{base: base, lim: sharedQuota.lim, err: sharedQuota.err}
	// Keep credentials and quota accounting on the configured endpoint.
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return true
}

func parseQuotaPolicy(raw string) (quotaPolicy, error) {
	var p quotaPolicy
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return p, errors.New("invalid " + quotaEnv + " JSON")
	}
	if dec.Decode(new(any)) != io.EOF {
		return p, errors.New("invalid " + quotaEnv + " JSON")
	}
	if p.Budget < 1 || p.WindowSeconds < 1 || p.WindowSeconds > 86400 ||
		p.Concurrency < 1 || p.Concurrency > 1000 || p.StartupSeconds < 0 ||
		p.StartupSeconds > 86400 || len(p.Tiers) == 0 {
		return p, errors.New(quotaEnv + ": invalid budget, window, concurrency, startup pause or tiers")
	}
	prev := 0
	for i, t := range p.Tiers {
		if t.MaxTokens <= prev || t.Units < 0 || t.Units > p.Budget ||
			(t.Units == 0 && i != len(p.Tiers)-1) {
			return p, errors.New(quotaEnv + ": invalid tier; max_tokens must increase and only the last tier can have zero units")
		}
		prev = t.MaxTokens
	}
	if p.ContextWindow < 0 || p.OutputReserve < 0 || (p.ContextWindow == 0 && p.OutputReserve != 0) ||
		(p.ContextWindow > 0 && (p.OutputReserve < 1 || p.OutputReserve >= p.ContextWindow)) {
		return p, errors.New(quotaEnv + ": invalid context window or output reserve")
	}
	if p.OutputField == "" {
		p.OutputField = "max_completion_tokens"
	}
	if p.OutputField != "max_tokens" && p.OutputField != "max_completion_tokens" {
		return p, errors.New(quotaEnv + ": invalid output field")
	}
	return p, nil
}

func newProcessQuota(p quotaPolicy) *processQuota {
	return &processQuota{
		policy: p,
		window: time.Duration(p.WindowSeconds) * time.Second,
		wait:   make(chan struct{}),
		block:  time.Now().Add(time.Duration(p.StartupSeconds) * time.Second),
	}
}

func (q *processQuota) signal() {
	close(q.wait)
	q.wait = make(chan struct{})
}

func (q *processQuota) acquire(ctx context.Context, units int) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		q.mu.Lock()
		now := time.Now()
		if q.stop {
			q.mu.Unlock()
			return errors.New("LLM quota: stopped after a repeated upstream 429")
		}
		until := q.block
		if !now.Before(q.last.Add(q.window)) {
			q.spent = 0
		}
		if units == 0 {
			if q.heavy.After(until) {
				until = q.heavy
			}
		} else if q.spent > q.policy.Budget-units {
			if resetAt := q.last.Add(q.window); resetAt.After(until) {
				until = resetAt
				q.block = resetAt
			}
		}
		if q.active < q.policy.Concurrency && !now.Before(until) {
			q.active++
			if units == 0 {
				q.heavy = now.Add(q.window)
			} else {
				q.spent += units
				q.last = now
			}
			q.mu.Unlock()
			return nil
		}
		wait := q.wait
		q.mu.Unlock()
		if until.After(now) {
			t := time.NewTimer(time.Until(until))
			select {
			case <-wait:
			case <-ctx.Done():
			case <-t.C:
			}
			t.Stop()
		} else {
			select {
			case <-wait:
			case <-ctx.Done():
			}
		}
	}
}

func (q *processQuota) release() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.active--
	q.signal()
}

func (q *processQuota) pause(delay time.Duration, stop bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if until := time.Now().Add(delay); until.After(q.block) {
		q.block = until
	}
	q.stop = q.stop || stop
	q.signal()
}

func quotaRetryAfter(value string, minimum time.Duration) time.Duration {
	value = strings.TrimSpace(value)
	if sec, err := strconv.ParseUint(value, 10, 64); err == nil {
		const maxSeconds = uint64((1<<63 - 1) / int64(time.Second))
		return max(minimum, time.Duration(min(sec, maxSeconds))*time.Second)
	}
	if when, err := http.ParseTime(value); err == nil {
		return max(minimum, time.Until(when))
	}
	return minimum
}

func quotaText(raw json.RawMessage) int {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return utf8.RuneCountInString(s)
	}
	return 0
}

type quotaMessage map[string]json.RawMessage

func quotaEstimate(path string, body map[string]json.RawMessage) (int, error) {
	if strings.HasSuffix(path, "/legacy/rag/chat/completions") ||
		(strings.HasSuffix(path, "/rag/chat/completions") && body["messages"] == nil) {
		var m string
		if len(body["message"]) == 0 || json.Unmarshal(body["message"], &m) != nil {
			return 0, errors.New("LLM quota: expected text message")
		}
		return (utf8.RuneCountInString(m) + 3) / 4, nil
	}
	var messages []quotaMessage
	if json.Unmarshal(body["messages"], &messages) != nil || messages == nil {
		return 0, errors.New("LLM quota: expected messages array")
	}
	size := 0
	for _, msg := range messages {
		size += quotaText(msg["content"])
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(msg["content"], &parts) == nil {
			for _, part := range parts {
				switch part.Type {
				case "text", "input_text", "output_text":
					size += utf8.RuneCountInString(part.Text)
				}
			}
		}
		for _, k := range []string{"role", "name", "tool_call_id", "refusal", "reasoning_content"} {
			size += quotaText(msg[k])
		}
		for _, k := range []string{"tool_calls", "function_call"} {
			if b := msg[k]; len(b) != 0 && string(b) != "null" {
				size += utf8.RuneCount(b)
			}
		}
	}
	return (size + 3) / 4, nil
}

func (p quotaPolicy) prepare(path string, payload []byte) (int, []byte, error) {
	var body map[string]json.RawMessage
	if json.Unmarshal(payload, &body) != nil || body == nil {
		return 0, nil, errors.New("LLM quota: expected JSON object")
	}
	tokens, err := quotaEstimate(path, body)
	if err != nil {
		return 0, nil, err
	}
	units := -1
	for _, t := range p.Tiers {
		if tokens <= t.MaxTokens {
			units = t.Units
			break
		}
	}
	if units < 0 {
		return 0, nil, fmt.Errorf("LLM quota (413): estimated input of %d tokens exceeds last tier", tokens)
	}
	if p.ContextWindow == 0 {
		return units, payload, nil
	}
	output := p.OutputReserve
	explicit := false
	for _, k := range []string{"max_tokens", "max_completion_tokens"} {
		if b, ok := body[k]; ok {
			var n int
			if explicit || json.Unmarshal(b, &n) != nil || n < 1 {
				return 0, nil, errors.New("LLM quota: expected a single positive output-token limit")
			}
			output, explicit = n, true
			delete(body, k)
		}
	}
	if tokens > p.ContextWindow-max(p.OutputReserve, output) {
		return 0, nil, errors.New("LLM quota (413): estimated input plus output reserve exceeds context window")
	}
	body[p.OutputField] = json.RawMessage(strconv.Itoa(output))
	payload, err = json.Marshal(body)
	return units, payload, err
}

type quotaTransport struct {
	base http.RoundTripper
	lim  *processQuota
	err  error
}

type quotaResponseBody struct {
	io.ReadCloser
	done func()
	once sync.Once
}

func (b *quotaResponseBody) Close() error {
	defer b.once.Do(b.done)
	return b.ReadCloser.Close()
}

func quotaDelay(ctx context.Context, wait time.Duration) error {
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (t *quotaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.err != nil {
		return nil, t.err
	}
	if req.Method != http.MethodPost || !strings.HasSuffix(req.URL.Path, "/chat/completions") {
		return t.base.RoundTrip(req)
	}
	const maxPayload = 16 << 20
	if req.Body == nil {
		return nil, errors.New("LLM quota: empty request")
	}
	payload, err := io.ReadAll(io.LimitReader(req.Body, maxPayload+1))
	req.Body.Close()
	if err != nil {
		return nil, err
	}
	if len(payload) > maxPayload {
		return nil, errors.New("LLM quota (413): request body too large")
	}
	units, payload, err := t.lim.policy.prepare(req.URL.Path, payload)
	if err != nil {
		return nil, err
	}
	ctx := req.Context()
	retried429 := false
	for attempt := 0; ; attempt++ {
		if err := t.lim.acquire(ctx, units); err != nil {
			return nil, err
		}
		next := req.Clone(ctx)
		next.Body = io.NopCloser(bytes.NewReader(payload))
		// Avoid replay by the underlying Transport; retries are budgeted here.
		next.GetBody = nil
		next.ContentLength = int64(len(payload))
		next.Header.Del("Content-Length")
		resp, err := t.base.RoundTrip(next)
		var retry bool
		var delay time.Duration
		if err != nil {
			var ne net.Error
			retry = !retried429 && attempt < 2 && errors.As(err, &ne) && ne.Timeout() && ctx.Err() == nil
			delay = time.Second << attempt
		} else if resp.StatusCode == http.StatusTooManyRequests {
			t.lim.pause(quotaRetryAfter(resp.Header.Get("Retry-After"), t.lim.window), retried429)
			retry = !retried429 && attempt < 2
			retried429 = true
		} else if resp.StatusCode >= 500 && resp.StatusCode < 600 && !retried429 && attempt < 2 {
			retry = true
			delay = time.Second << attempt
		}
		if !retry && err == nil {
			resp.Body = &quotaResponseBody{ReadCloser: resp.Body, done: t.lim.release}
			return resp, nil
		}
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		t.lim.release()
		if !retry {
			return nil, err
		}
		if err := quotaDelay(ctx, delay); err != nil {
			return nil, err
		}
	}
}
