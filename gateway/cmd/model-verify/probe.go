package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const (
	probeReportSchema    = "malibu.model-probe-report.v1"
	maxProbeResponseByte = 4 << 20
	maxProbeDetailBytes  = 240
	probeChatPrompt      = "Reply with the single word ok."
	probeVisionPrompt    = "What single color fills this image? Answer with one word."
	probeToolPrompt      = "What is the weather in Paris right now? Use the get_weather tool."
	probeCustomPrompt    = "Call the emit_text tool with the text hello."
	probeJSONPrompt      = "Return a JSON object with a single key named ok whose value is true."

	resultPass        = "pass"
	resultFail        = "fail"
	resultSkipped     = "skipped"
	resultUnavailable = "unavailable"

	// probeImageSide is the edge of the solid red probe image. A 1x1 image is
	// degenerate after vision-encoder resizing and produced false negatives.
	probeImageSide = 64
	// effortMaxTokens leaves room for upstream thinking budgets so an effort
	// is not rejected only because the probe asked for too few tokens.
	effortMaxTokens = 2048
	retryDelay      = 3 * time.Second
)

var (
	validFinishReasons = map[string]bool{"stop": true, "length": true, "tool_calls": true, "content_filter": true, "function_call": true}
	redWordRe          = regexp.MustCompile(`(?i)\bred\b`)
	cannotSeeRe        = regexp.MustCompile(`(?i)(can(?:no|')t|unable to|not able to|don't have the ability to) (?:see|view|process|analy[sz]e|access) (?:the |this |any )?image|no image (?:was )?(?:provided|attached)`)
)

type probeConfig struct {
	APIBase     string
	APIKey      string
	Concurrency int
	Timeout     time.Duration
	Client      *http.Client
	// StrictMetadata makes registry/live metadata drift fail the run. PRs run
	// advisory because production serves the old values until the merged
	// registry is deployed; scheduled runs on main are strict.
	StrictMetadata bool
	RetryDelay     time.Duration
	// FullRun reports live models that have no registry entry.
	FullRun bool
	// AllModels is the full registry, used to resolve live ids by alias.
	AllModels []Model
	// Public strips per-check details (status codes, error codes, token
	// counts) from reports and logs that land in public CI output.
	Public bool
}

type checkResult struct {
	Name       string `json:"name"`
	Pass       bool   `json:"pass"`
	HTTPStatus int    `json:"http_status,omitempty"`
	Detail     string `json:"detail,omitempty"`
	LatencyMS  int64  `json:"latency_ms"`
	// Unavailable marks a check that could not run because the route had no
	// serving capacity (HTTP 429/502/503 after one retry). It is not a pass.
	Unavailable bool `json:"unavailable,omitempty"`
	// Advisory marks a failed check that does not fail the run.
	Advisory bool `json:"advisory,omitempty"`
}

type modelReport struct {
	ID     string `json:"id"`
	Result string `json:"result"`
	Reason string `json:"reason,omitempty"`
	// Verified is the registry verification status at probe time.
	Verified bool `json:"verified"`
	// Blocking marks a failure that fails the run: a verified model that
	// regressed, or (with strict metadata) any drift from /v1/models.
	// Failures of unverified models are known defects and are reported only.
	Blocking bool `json:"blocking,omitempty"`
	// ClaimsSHA256 binds a passing result to the exact registry claims probed.
	ClaimsSHA256 string        `json:"claims_sha256"`
	Checks       []checkResult `json:"checks"`
}

type probeReport struct {
	SchemaVersion string        `json:"schema_version"`
	APIBase       string        `json:"api_base"`
	StartedAt     string        `json:"started_at"`
	FinishedAt    string        `json:"finished_at"`
	Models        []modelReport `json:"models"`
	// UnregisteredLive lists /v1/models ids with no registry id or alias
	// (strict full runs only).
	UnregisteredLive []string `json:"unregistered_live,omitempty"`
	strict           bool
}

// Failed reports whether any probed model failed.
func (r probeReport) Failed() bool {
	if r.strict && len(r.UnregisteredLive) > 0 {
		return true
	}
	for _, m := range r.Models {
		if m.Blocking {
			return true
		}
	}
	return false
}

type liveCaps struct {
	Vision                    bool     `json:"vision"`
	Tools                     bool     `json:"tools"`
	CustomTools               bool     `json:"custom_tools"`
	Reasoning                 bool     `json:"reasoning"`
	ReasoningField            string   `json:"reasoning_field"`
	ResponseFormat            bool     `json:"response_format"`
	SupportedReasoningEfforts []string `json:"supported_reasoning_efforts"`
}

type liveModel struct {
	ID              string   `json:"id"`
	Modality        string   `json:"modality"`
	Available       *bool    `json:"available"`
	ContextLength   int      `json:"context_length"`
	MaxOutputTokens int64    `json:"max_output_tokens"`
	Created         int64    `json:"created"`
	Aliases         []string `json:"aliases"`
	Capabilities    liveCaps `json:"capabilities"`
}

// validateAPIBase accepts https URLs, or http only for loopback test servers.
func validateAPIBase(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("-api-base must be an absolute URL without userinfo, query, or fragment")
	}
	switch u.Scheme {
	case "https":
	case "http":
		ip := net.ParseIP(u.Hostname())
		if ip == nil || !ip.IsLoopback() {
			return "", errors.New("-api-base must use https (http is allowed only for loopback test servers)")
		}
	default:
		return "", errors.New("-api-base must use https")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

type prober struct {
	cfg probeConfig
}

func (p *prober) redact(s string) string {
	if p.cfg.APIKey != "" {
		s = strings.ReplaceAll(s, p.cfg.APIKey, "<redacted>")
	}
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > maxProbeDetailBytes {
		s = s[:maxProbeDetailBytes] + "..."
	}
	return s
}

var errorCodeRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// errorCode extracts only the machine-readable error code/type from an error
// body. Raw upstream messages are never logged: probe reports and CI summaries
// are public, and messages could carry upstream details.
func errorCode(raw []byte) string {
	var doc struct {
		Error struct {
			Code any    `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "none"
	}
	for _, c := range []string{fmt.Sprint(doc.Error.Code), doc.Error.Type} {
		if c != "<nil>" && errorCodeRe.MatchString(c) {
			return c
		}
	}
	return "none"
}

func (p *prober) do(ctx context.Context, method, path string, body any) (int, []byte, http.Header, error) {
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, nil, err
		}
		rdr = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(ctx, p.cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, p.cfg.APIBase+path, rdr)
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+p.cfg.APIKey)
	req.Header.Set("User-Agent", "malibu-model-verify/1")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.cfg.Client.Do(req)
	if err != nil {
		return 0, nil, nil, errors.New(p.redact(err.Error()))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxProbeResponseByte+1))
	if err != nil {
		return resp.StatusCode, nil, resp.Header, err
	}
	if len(raw) > maxProbeResponseByte {
		return resp.StatusCode, nil, resp.Header, fmt.Errorf("response exceeds %d bytes", maxProbeResponseByte)
	}
	return resp.StatusCode, raw, resp.Header, nil
}

func (p *prober) fetchLiveModels(ctx context.Context) (map[string]liveModel, error) {
	status, raw, _, err := p.do(ctx, http.MethodGet, "/models", nil)
	if err != nil {
		return nil, fmt.Errorf("GET /models: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("GET /models: HTTP %d (error code %s)", status, errorCode(raw))
	}
	var doc struct {
		Data []liveModel `json:"data"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("GET /models decode: %w", err)
	}
	out := make(map[string]liveModel, len(doc.Data))
	for _, m := range doc.Data {
		// Routed media models (SPEC-006-R032/R033/R041) are listed alongside
		// chat models but are not chat registry entries.
		switch strings.ToLower(strings.TrimSpace(m.Modality)) {
		case "image", "video", "speech", "transcription", "realtime":
			continue
		}
		out[m.ID] = m
	}
	return out, nil
}

type chatMessage struct {
	Content          json.RawMessage `json:"content"`
	ReasoningContent string          `json:"reasoning_content"`
	ToolCalls        []struct {
		Type     string `json:"type"`
		Function *struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
		Custom *struct {
			Name  string `json:"name"`
			Input string `json:"input"`
		} `json:"custom"`
	} `json:"tool_calls"`
}

type chatUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type chatResponse struct {
	Choices []struct {
		FinishReason string      `json:"finish_reason"`
		Message      chatMessage `json:"message"`
	} `json:"choices"`
	Usage *chatUsage `json:"usage"`
}

func (c chatMessage) text() string {
	var s string
	if err := json.Unmarshal(c.Content, &s); err == nil {
		return s
	}
	return ""
}

func lowestEffort(m Model) string {
	if !m.Capabilities.Reasoning {
		return ""
	}
	best, bestRank := "", len(config.CanonicalReasoningEffortOrder)
	for _, e := range m.Capabilities.SupportedReasoningEfforts {
		for rank, level := range config.CanonicalReasoningEffortOrder {
			if level == e && rank < bestRank {
				best, bestRank = e, rank
			}
		}
	}
	return best
}

func chatBody(m Model, maxTokens int, content any, extra map[string]any) map[string]any {
	body := map[string]any{
		"model":      m.ID,
		"messages":   []map[string]any{{"role": "user", "content": content}},
		"max_tokens": maxTokens,
	}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

func lowestNonZeroEffort(m Model) string {
	if !m.Capabilities.Reasoning {
		return ""
	}
	best, bestRank := "", len(config.CanonicalReasoningEffortOrder)
	for _, e := range m.Capabilities.SupportedReasoningEfforts {
		if e == "none" {
			continue
		}
		for rank, level := range config.CanonicalReasoningEffortOrder {
			if level == e && rank < bestRank {
				best, bestRank = e, rank
			}
		}
	}
	if best == "" {
		return lowestEffort(m)
	}
	return best
}

func withLowestNonZeroEffort(m Model, extra map[string]any) map[string]any {
	if e := lowestNonZeroEffort(m); e != "" {
		if extra == nil {
			extra = map[string]any{}
		}
		extra["reasoning_effort"] = e
	}
	return extra
}

func withLowestEffort(m Model, extra map[string]any) map[string]any {
	if e := lowestEffort(m); e != "" {
		if extra == nil {
			extra = map[string]any{}
		}
		extra["reasoning_effort"] = e
	}
	return extra
}

var redPixelDataURI = func() string {
	img := image.NewRGBA(image.Rect(0, 0, probeImageSide, probeImageSide))
	for y := 0; y < probeImageSide; y++ {
		for x := 0; x < probeImageSide; x++ {
			img.Set(x, y, color.RGBA{R: 255, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
}()

func visionContent() []map[string]any {
	return []map[string]any{
		{"type": "text", "text": probeVisionPrompt},
		{"type": "image_url", "image_url": map[string]any{"url": redPixelDataURI}},
	}
}

// runCheck executes one chat request and applies assert to a 200 response.
func isAvailabilityStatus(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusBadGateway || status == http.StatusServiceUnavailable
}

func (p *prober) sleep(ctx context.Context) {
	t := time.NewTimer(p.cfg.RetryDelay)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func (p *prober) runCheck(ctx context.Context, name string, body map[string]any, wantStatus int, assert func(status int, raw []byte) error) checkResult {
	start := time.Now()
	status, raw, _, err := p.do(ctx, http.MethodPost, "/chat/completions", body)
	if err == nil && isAvailabilityStatus(status) {
		p.sleep(ctx)
		status, raw, _, err = p.do(ctx, http.MethodPost, "/chat/completions", body)
	}
	res := checkResult{Name: name, HTTPStatus: status, LatencyMS: time.Since(start).Milliseconds()}
	switch {
	case err == nil && isAvailabilityStatus(status):
		res.Unavailable = true
		res.Detail = fmt.Sprintf("route unavailable: HTTP %d (error code %s)", status, errorCode(raw))
	case err != nil:
		res.Detail = p.redact(err.Error())
	case status != wantStatus:
		res.Detail = fmt.Sprintf("want HTTP %d, got %d (error code %s)", wantStatus, status, errorCode(raw))
	default:
		if aErr := assert(status, raw); aErr != nil {
			res.Detail = p.redact(aErr.Error())
		} else {
			res.Pass = true
		}
	}
	return res
}

func decodeChat(raw []byte) (chatResponse, error) {
	var cr chatResponse
	if err := json.Unmarshal(raw, &cr); err != nil {
		return cr, fmt.Errorf("decode: %w", err)
	}
	if len(cr.Choices) == 0 {
		return cr, errors.New("response has no choices")
	}
	return cr, nil
}

func checkUsage(u *chatUsage) error {
	if u == nil || u.PromptTokens <= 0 || u.TotalTokens <= 0 || u.CompletionTokens < 0 {
		return errors.New("usage must report prompt_tokens > 0 and total_tokens > 0")
	}
	return nil
}

func (p *prober) checkChatBasic(ctx context.Context, m Model) checkResult {
	limit := m.MaxPromptTokens()
	res := p.runCheck(ctx, "chat_basic", chatBody(m, 64, probeChatPrompt, nil), http.StatusOK, func(_ int, raw []byte) error {
		cr, err := decodeChat(raw)
		if err != nil {
			return err
		}
		if fr := cr.Choices[0].FinishReason; !validFinishReasons[fr] {
			return fmt.Errorf("invalid finish_reason %q", fr)
		}
		if err := checkUsage(cr.Usage); err != nil {
			return err
		}
		if cr.Usage.PromptTokens > limit {
			return fmt.Errorf("hidden prompt bloat: prompt_tokens=%d > %d for a 10-token prompt", cr.Usage.PromptTokens, limit)
		}
		return nil
	})
	return res
}

func (p *prober) checkVision(ctx context.Context, m Model) checkResult {
	if !m.Capabilities.Vision {
		return p.runCheck(ctx, "vision_rejected", chatBody(m, 16, visionContent(), nil), http.StatusBadRequest, func(_ int, raw []byte) error {
			if errorCode(raw) != "unsupported_media" {
				return fmt.Errorf("HTTP 400 without unsupported_media code (error code %s)", errorCode(raw))
			}
			return nil
		})
	}
	return p.runCheck(ctx, "vision_red_pixel", chatBody(m, 1024, visionContent(), withLowestEffort(m, nil)), http.StatusOK, func(_ int, raw []byte) error {
		cr, err := decodeChat(raw)
		if err != nil {
			return err
		}
		text := cr.Choices[0].Message.text()
		if cannotSeeRe.MatchString(text) {
			return errors.New("model reports it cannot see the image")
		}
		if !redWordRe.MatchString(text) {
			return fmt.Errorf("model answer (%d chars) did not identify red", len(text))
		}
		return nil
	})
}

func (p *prober) checkTools(ctx context.Context, m Model) checkResult {
	tools := []map[string]any{{
		"type": "function",
		"function": map[string]any{
			"name":        "get_weather",
			"description": "Get the current weather for a city.",
			"parameters": map[string]any{
				"type":                 "object",
				"properties":           map[string]any{"city": map[string]any{"type": "string"}},
				"required":             []string{"city"},
				"additionalProperties": false,
			},
		},
	}}
	// "auto" plus an explicit instruction tests the tools capability itself;
	// tool_choice="required" support is a separate, narrower claim. Use the
	// lowest non-"none" effort so models that reject reasoning_effort="none"
	// with tools (such as GPT-6.2) are probed cleanly.
	extra := withLowestNonZeroEffort(m, map[string]any{"tools": tools, "tool_choice": "auto"})
	return p.runCheck(ctx, "tools_function_call", chatBody(m, 1024, probeToolPrompt, extra), http.StatusOK, func(_ int, raw []byte) error {
		cr, err := decodeChat(raw)
		if err != nil {
			return err
		}
		calls := cr.Choices[0].Message.ToolCalls
		if len(calls) == 0 {
			return errors.New("no tool_calls in response")
		}
		fn := calls[0].Function
		if calls[0].Type != "function" || fn == nil || fn.Name != "get_weather" {
			return fmt.Errorf("unexpected tool call: type=%q", calls[0].Type)
		}
		var args map[string]any
		if err := json.Unmarshal([]byte(fn.Arguments), &args); err != nil {
			return fmt.Errorf("tool arguments are not a JSON object: %v", err)
		}
		if city, _ := args["city"].(string); city == "" {
			return errors.New("tool arguments missing city")
		}
		return nil
	})
}

func (p *prober) checkCustomTools(ctx context.Context, m Model) checkResult {
	tools := []map[string]any{{
		"type":   "custom",
		"custom": map[string]any{"name": "emit_text", "description": "Emit raw text exactly as given."},
	}}
	extra := withLowestNonZeroEffort(m, map[string]any{
		"tools":       tools,
		"tool_choice": map[string]any{"type": "custom", "custom": map[string]any{"name": "emit_text"}},
	})
	return p.runCheck(ctx, "custom_tools_passthrough", chatBody(m, 1024, probeCustomPrompt, extra), http.StatusOK, func(_ int, raw []byte) error {
		cr, err := decodeChat(raw)
		if err != nil {
			return err
		}
		calls := cr.Choices[0].Message.ToolCalls
		if len(calls) == 0 {
			return errors.New("no tool_calls in response; custom tool was dropped")
		}
		for _, call := range calls {
			if call.Type != "custom" || call.Custom == nil || call.Custom.Name != "emit_text" || call.Custom.Input == "" {
				return fmt.Errorf("expected a type=custom emit_text call with input, got type=%q", call.Type)
			}
		}
		return nil
	})
}

func (p *prober) checkEffort(ctx context.Context, m Model, effort string) checkResult {
	return p.runCheck(ctx, "reasoning_effort:"+effort, chatBody(m, effortMaxTokens, probeChatPrompt, map[string]any{"reasoning_effort": effort}), http.StatusOK, func(_ int, raw []byte) error {
		_, err := decodeChat(raw)
		return err
	})
}

func (p *prober) checkResponseFormat(ctx context.Context, m Model) checkResult {
	extra := withLowestEffort(m, map[string]any{"response_format": map[string]any{"type": "json_object"}})
	return p.runCheck(ctx, "response_format_json", chatBody(m, 1024, probeJSONPrompt, extra), http.StatusOK, func(_ int, raw []byte) error {
		cr, err := decodeChat(raw)
		if err != nil {
			return err
		}
		text := strings.TrimSpace(cr.Choices[0].Message.text())
		text = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(text, "```json"), "```"), "```")
		var obj map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(text)), &obj); err != nil || obj == nil {
			return fmt.Errorf("content is not a JSON object (%d chars)", len(text))
		}
		return nil
	})
}

func (p *prober) checkStream(ctx context.Context, m Model) checkResult {
	body := chatBody(m, 64, probeChatPrompt, withLowestEffort(m, map[string]any{
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
	}))
	start := time.Now()
	res := checkResult{Name: "stream_sse"}
	finish := func(detail string) checkResult {
		res.LatencyMS = time.Since(start).Milliseconds()
		res.Detail = p.redact(detail)
		res.Pass = detail == ""
		return res
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return finish(err.Error())
	}
	ctx, cancel := context.WithTimeout(ctx, p.cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.APIBase+"/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return finish(err.Error())
	}
	req.Header.Set("Authorization", "Bearer "+p.cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("User-Agent", "malibu-model-verify/1")
	resp, err := p.cfg.Client.Do(req)
	if err != nil {
		return finish(err.Error())
	}
	defer resp.Body.Close()
	res.HTTPStatus = resp.StatusCode
	if isAvailabilityStatus(resp.StatusCode) {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		res.Unavailable = true
		return finish(fmt.Sprintf("route unavailable: HTTP %d (error code %s)", resp.StatusCode, errorCode(b)))
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return finish(fmt.Sprintf("want HTTP 200, got %d (error code %s)", resp.StatusCode, errorCode(b)))
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		return finish(fmt.Sprintf("Content-Type %q is not text/event-stream", ct))
	}
	scanner := bufio.NewScanner(io.LimitReader(resp.Body, maxProbeResponseByte))
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	chunks, done := 0, false
	finishReason := ""
	var usage *chatUsage
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			done = true
			break
		}
		var chunk struct {
			Choices []struct {
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage *chatUsage      `json:"usage"`
			Error json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			return finish(fmt.Sprintf("invalid SSE chunk JSON: %v", err))
		}
		if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
			return finish(fmt.Sprintf("stream error event (error code %s)", errorCode([]byte(`{"error":`+string(chunk.Error)+`}`))))
		}
		chunks++
		for _, c := range chunk.Choices {
			if c.FinishReason != nil && *c.FinishReason != "" {
				finishReason = *c.FinishReason
			}
		}
		if chunk.Usage != nil {
			usage = chunk.Usage
		}
	}
	if err := scanner.Err(); err != nil {
		return finish(fmt.Sprintf("read stream: %v", err))
	}
	switch {
	case chunks == 0:
		return finish("stream produced no data chunks")
	case !validFinishReasons[finishReason]:
		return finish(fmt.Sprintf("missing or invalid terminal finish_reason %q", finishReason))
	case checkUsage(usage) != nil:
		return finish("stream_options.include_usage=true but no usage chunk with prompt/total tokens")
	case !done:
		return finish("stream ended without data: [DONE]")
	}
	return finish("")
}

func expectedLiveAliases(m Model, liveID string) []string {
	if strings.EqualFold(liveID, m.ID) {
		return append([]string(nil), m.Aliases...)
	}
	seen := map[string]bool{strings.ToLower(liveID): true}
	var out []string
	add := func(s string) {
		if s == "" {
			return
		}
		l := strings.ToLower(s)
		if seen[l] {
			return
		}
		seen[l] = true
		out = append(out, s)
	}
	add(m.ID)
	for _, a := range m.Aliases {
		add(a)
	}
	sort.Strings(out)
	return out
}

func findLiveModel(m Model, live map[string]liveModel) (liveModel, bool) {
	if m.PublicID != "" {
		if lm, ok := live[m.PublicID]; ok {
			return lm, true
		}
	}
	if lm, ok := live[m.ID]; ok {
		return lm, true
	}
	primary := make([]string, 0, 2)
	if m.PublicID != "" {
		primary = append(primary, m.PublicID)
	}
	primary = append(primary, m.ID)
	all := append(append([]string(nil), primary...), m.Aliases...)
	for _, id := range sortedKeys(live) {
		lm := live[id]
		for _, c := range all {
			if strings.EqualFold(lm.ID, c) {
				return lm, true
			}
		}
		for _, p := range primary {
			for _, a := range lm.Aliases {
				if strings.EqualFold(a, p) {
					return lm, true
				}
			}
		}
	}
	return liveModel{}, false
}

func checkMetadata(m Model, lm liveModel) checkResult {
	var diffs []string
	diff := func(field string, want, got any) {
		if fmt.Sprint(want) != fmt.Sprint(got) {
			diffs = append(diffs, fmt.Sprintf("%s registry=%v live=%v", field, want, got))
		}
	}
	c := m.Capabilities
	diff("context_window", m.ContextWindow, lm.ContextLength)
	diff("max_output_tokens", m.MaxOutputTokens, lm.MaxOutputTokens)
	diff("vision", c.Vision, lm.Capabilities.Vision)
	diff("tools", c.Tools, lm.Capabilities.Tools)
	diff("custom_tools", c.CustomTools, lm.Capabilities.CustomTools)
	diff("reasoning", c.Reasoning, lm.Capabilities.Reasoning)
	diff("reasoning_field", c.ReasoningField, lm.Capabilities.ReasoningField)
	diff("response_format", c.ResponseFormat, lm.Capabilities.ResponseFormat)
	diff("supported_reasoning_efforts", c.SupportedReasoningEfforts, lm.Capabilities.SupportedReasoningEfforts)
	liveAliases := append([]string(nil), lm.Aliases...)
	sort.Strings(liveAliases)
	diff("aliases", expectedLiveAliases(m, lm.ID), liveAliases)
	res := checkResult{Name: "metadata_parity", Pass: len(diffs) == 0}
	if len(diffs) > 0 {
		res.Detail = strings.Join(diffs, "; ")
	}
	return res
}

func checkCreatedMetadata(m Model, lm liveModel) checkResult {
	if m.Created == lm.Created {
		return checkResult{Name: "created_parity", Pass: true}
	}
	return checkResult{
		Name:     "created_parity",
		Pass:     false,
		Advisory: true,
		Detail:   fmt.Sprintf("created registry=%d live=%d", m.Created, lm.Created),
	}
}

func (p *prober) probeModel(ctx context.Context, m Model, live map[string]liveModel) modelReport {
	rep := p.probeModelChecks(ctx, m, live)
	rep.Verified = m.Verification != nil
	rep.ClaimsSHA256 = ClaimsSHA256(m)
	if rep.Result == resultFail {
		metaFail := false
		for _, c := range rep.Checks {
			if c.Name == "metadata_parity" && !c.Pass && !c.Advisory {
				metaFail = true
			}
		}
		notListed := len(rep.Checks) == 0
		rep.Blocking = rep.Verified || metaFail || (notListed && p.cfg.StrictMetadata)
	}
	if p.cfg.Public {
		for i := range rep.Checks {
			rep.Checks[i].Detail = ""
			rep.Checks[i].HTTPStatus = 0
		}
	}
	return rep
}

func (p *prober) probeModelChecks(ctx context.Context, m Model, live map[string]liveModel) modelReport {
	rep := modelReport{ID: m.ID}
	lm, ok := findLiveModel(m, live)
	if !ok {
		rep.Result = resultFail
		rep.Reason = "not listed by GET /models"
		return rep
	}
	meta := checkMetadata(m, lm)
	meta.Advisory = !meta.Pass && !p.cfg.StrictMetadata
	rep.Checks = append(rep.Checks, meta, checkCreatedMetadata(m, lm))
	if lm.Available != nil && !*lm.Available {
		rep.Result = resultSkipped
		rep.Reason = "listed as unavailable (no serving capacity); behavioral probes skipped"
		if !meta.Pass && !meta.Advisory {
			rep.Result = resultFail
		}
		return rep
	}
	if m.TrustTier == trustTierTEE {
		// TEE models are served only over EHBP; a plain HTTPS probe cannot
		// exercise them, so assert the EHBP-only gate instead of skipping.
		rep.Checks = append(rep.Checks, p.checkTEEEHBPRequired(ctx, m))
	} else {
		rep.Checks = append(rep.Checks, p.behavioralChecks(ctx, m)...)
	}
	rep.Result = resultPass
	unavailable := false
	for _, c := range rep.Checks {
		switch {
		case c.Pass || c.Advisory:
		case c.Unavailable:
			unavailable = true
		default:
			rep.Result = resultFail
		}
	}
	if rep.Result == resultPass && unavailable {
		// Capacity outages are runtime state, not registry defects; the model
		// stays unverified for this run without failing it.
		rep.Result = resultUnavailable
		rep.Reason = "route unavailable during probes (HTTP 429/502/503 after retry)"
	}
	return rep
}

// behavioralChecks runs the capability probes for a plain-HTTPS model.
func (p *prober) behavioralChecks(ctx context.Context, m Model) []checkResult {
	var checks []checkResult
	checks = append(checks, p.checkChatBasic(ctx, m), p.checkVision(ctx, m))
	if m.Capabilities.Tools {
		checks = append(checks, p.checkTools(ctx, m))
	}
	if m.Capabilities.CustomTools {
		checks = append(checks, p.checkCustomTools(ctx, m))
	}
	for _, e := range m.Capabilities.SupportedReasoningEfforts {
		checks = append(checks, p.checkEffort(ctx, m, e))
	}
	if m.Capabilities.ResponseFormat {
		checks = append(checks, p.checkResponseFormat(ctx, m))
	}
	stream := p.checkStream(ctx, m)
	if stream.Unavailable {
		p.sleep(ctx)
		stream = p.checkStream(ctx, m)
	}
	checks = append(checks, stream)
	return checks
}

// checkTEEEHBPRequired asserts a TEE-only model refuses plain HTTPS with HTTP
// 400 ehbp_required. A 200 means the EHBP-only gate is broken and must fail.
func (p *prober) checkTEEEHBPRequired(ctx context.Context, m Model) checkResult {
	return p.runCheck(ctx, "tee_ehbp_required", chatBody(m, 16, probeChatPrompt, nil), http.StatusBadRequest, func(_ int, raw []byte) error {
		if code := errorCode(raw); code != "ehbp_required" {
			return fmt.Errorf("HTTP 400 without ehbp_required code (error code %s)", code)
		}
		return nil
	})
}

// RunProbes executes live capability conformance probes for the given models.
func RunProbes(ctx context.Context, cfg probeConfig, models []Model) (probeReport, error) {
	rep := probeReport{SchemaVersion: probeReportSchema, APIBase: cfg.APIBase, StartedAt: time.Now().UTC().Format(time.RFC3339)}
	if cfg.APIKey == "" {
		return rep, errors.New("MALIBU_API_KEY is not set")
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 4
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 120 * time.Second
	}
	if cfg.RetryDelay <= 0 {
		cfg.RetryDelay = retryDelay
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{
			// Never follow redirects: the bearer key must only reach -api-base.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	p := &prober{cfg: cfg}
	live, err := p.fetchLiveModels(ctx)
	if err != nil {
		return rep, err
	}
	rep.strict = cfg.StrictMetadata
	if cfg.FullRun {
		for _, id := range sortedKeys(live) {
			if _, ok := resolveModelByKey(cfg.AllModels, id); !ok {
				rep.UnregisteredLive = append(rep.UnregisteredLive, id)
			}
		}
	}
	rep.Models = make([]modelReport, len(models))
	sem := make(chan struct{}, cfg.Concurrency)
	var wg sync.WaitGroup
	for i, m := range models {
		wg.Add(1)
		go func(i int, m Model) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			rep.Models[i] = p.probeModel(ctx, m, live)
		}(i, m)
	}
	wg.Wait()
	rep.FinishedAt = time.Now().UTC().Format(time.RFC3339)
	return rep, nil
}

// SummaryMarkdown renders a compact table for GITHUB_STEP_SUMMARY.
func (r probeReport) SummaryMarkdown() string {
	var b strings.Builder
	b.WriteString("## Model registry live probes\n\n")
	if len(r.UnregisteredLive) > 0 {
		fmt.Fprintf(&b, "Live models with no registry entry: %s\n\n", strings.Join(r.UnregisteredLive, ", "))
	}
	b.WriteString("| Model | Result | Verified | Blocking | Failed checks |\n|---|---|---|---|---|\n")
	for _, m := range r.Models {
		var failed []string
		for _, c := range m.Checks {
			if !c.Pass {
				label := ""
				if c.Advisory {
					label = " (advisory)"
				}
				entry := fmt.Sprintf("`%s`%s", c.Name, label)
				if c.Detail != "" {
					entry += ": " + strings.ReplaceAll(c.Detail, "|", "/")
				}
				failed = append(failed, entry)
			}
		}
		if m.Reason != "" {
			failed = append(failed, m.Reason)
		}
		fmt.Fprintf(&b, "| `%s` | %s | %v | %v | %s |\n", m.ID, m.Result, m.Verified, m.Blocking, strings.Join(failed, "<br>"))
	}
	return b.String()
}
