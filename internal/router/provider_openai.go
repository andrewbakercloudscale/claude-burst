package router

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
)

// OpenAICompatibleProvider forwards requests to an OpenAI-compatible
// chat-completions endpoint (e.g. Together AI), translating Anthropic's
// Messages wire format to/from OpenAI's chat-completions format in both
// directions -- including streaming SSE and tool calls.
//
// Two failover modes, selected purely by whether modelMap is populated:
//   - "fixed failover" (modelMap empty): every Claude model -- sonnet, opus,
//     haiku -- is sent to the single configured model. Simple, and the only
//     option when the secondary only has one model worth using at all.
//   - "consistent failover" (modelMap non-empty): the requested Claude model
//     is looked up in modelMap first, so e.g. opus can fail over to a
//     stronger/pricier third-party model while sonnet/haiku fail over to a
//     cheaper one. model is still required in this mode as the fallback
//     target for any Claude model with no explicit entry.
type OpenAICompatibleProvider struct {
	name            string
	base            *url.URL
	model           string
	modelMap        map[string]string
	keychainService string
	apiKeyEnvVar    string
	// cred is the key once read: see credential.
	cred   credential
	logger *log.Logger
	// prune is nil when pruning is off. Only ever set on the secondary
	// slot (router.New); see prune.go.
	prune atomic.Pointer[prunePolicy]
}

func NewOpenAICompatibleProvider(name string, base *url.URL, model string, modelMap map[string]string, keychainService, apiKeyEnvVar string) *OpenAICompatibleProvider {
	return &OpenAICompatibleProvider{name: name, base: base, model: model, modelMap: modelMap, keychainService: keychainService, apiKeyEnvVar: apiKeyEnvVar}
}

func (p *OpenAICompatibleProvider) Name() string { return p.name }

// CredentialReady reports whether the endpoint's key can be loaded, reading
// it again: this is the check that notices a key added, changed or removed.
func (p *OpenAICompatibleProvider) CredentialReady() error {
	_, err := p.cred.refresh(p.keychainService, p.apiKeyEnvVar)
	return err
}

func (p *OpenAICompatibleProvider) Prepare(ctx context.Context, in *http.Request, body []byte) (*http.Request, string, error) {
	requestedModel := requestModel(body)

	key, err := p.cred.get(p.keychainService, p.apiKeyEnvVar)
	if err != nil {
		return nil, "", &ProviderError{
			Status: http.StatusServiceUnavailable, Stage: "keychain_load", Model: requestedModel,
			Err: fmt.Errorf("%s overflow unavailable: %w. Run: claude-burst keychain-set --provider %s", p.name, err, p.name),
		}
	}

	targetModel := p.targetFor(requestedModel)

	var st pruneStats
	if pol := p.prune.Load(); pol != nil && !pruneOff(ctx) {
		body, st = pruneAnthropicRequest(body, *pol)
		if st.bytesRemoved > 0 && p.logger != nil {
			p.logger.Printf("req=%s prune route=%s stubbed=%d truncated=%d bytes_removed=%d",
				requestIDFrom(ctx), p.name, st.stubbed, st.truncated, st.bytesRemoved)
		}
	}

	openaiBody, droppedTools, err := translateAnthropicRequest(body, targetModel)
	if err != nil {
		return nil, "", &ProviderError{Status: http.StatusBadGateway, Stage: "request_translation", Model: requestedModel, Err: err}
	}
	if len(droppedTools) > 0 && p.logger != nil {
		// %q: a tool's name is whatever the request said it was.
		p.logger.Printf("route=%s model=%q dropped server-only tools (no input_schema, unsupported by an OpenAI-compatible endpoint): %q",
			p.name, requestedModel, strings.Join(droppedTools, ","))
	}

	u := *p.base
	u.Path = strings.TrimRight(u.Path, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(withPruneStats(ctx, st), http.MethodPost, u.String(), bytes.NewReader(openaiBody))
	if err != nil {
		return nil, "", &ProviderError{Status: http.StatusBadGateway, Stage: "build_request", Model: requestedModel, Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	// Deliberately not copying any inbound headers: Claude Code's
	// Authorization/x-api-key/anthropic-* headers belong to a completely
	// different, incompatible auth scheme and must never reach a
	// third-party endpoint.
	return req, requestedModel, nil
}

// targetFor resolves the upstream model for a requested Claude model: the
// modelMap entry when "consistent failover" is configured, else the fixed
// model. Shared by Prepare and ServeModel so the two can never disagree.
func (p *OpenAICompatibleProvider) targetFor(requestedModel string) string {
	if mapped := p.modelMap[requestedModel]; mapped != "" {
		return mapped
	}
	return p.model
}

// ServeModel implements ServeModeler. See that interface for why Prepare cannot
// return this value directly.
func (p *OpenAICompatibleProvider) ServeModel(requestedModel string) string {
	return p.targetFor(requestedModel)
}

func (p *OpenAICompatibleProvider) TranslateResponse(w http.ResponseWriter, resp *http.Response, model string) (tokenUsage, error) {
	defer resp.Body.Close()
	ct := strings.ToLower(resp.Header.Get("content-type"))
	if strings.Contains(ct, "text/event-stream") {
		return translateOpenAIStream(w, resp.Body, model)
	}
	tok, err := translateOpenAINonStream(w, resp.Body, model)
	if err != nil {
		// Nothing has been written yet (every error return precedes the
		// write), so the client can be told. Until 2026-10-03 it got an
		// empty 200, which Claude Code reads as an empty reply.
		writeAnthropicError(w, http.StatusBadGateway, "api_error",
			"Claude Burst: the secondary's reply could not be translated ("+err.Error()+")")
	}
	return tok, err
}

// writeAnthropicError answers with an error in the Messages API's own shape,
// so Claude Code shows the message and treats it as an API error.
func writeAnthropicError(w http.ResponseWriter, status int, kind, msg string) {
	b, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]any{"type": kind, "message": msg}})
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// --- request translation: Anthropic Messages -> OpenAI chat-completions ---

func translateAnthropicRequest(body []byte, targetModel string) ([]byte, []string, error) {
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, nil, fmt.Errorf("request body is not valid JSON")
	}

	var oaiMessages []map[string]any

	if sys, ok := req["system"]; ok {
		if text := flattenTextContent(sys); text != "" {
			oaiMessages = append(oaiMessages, map[string]any{"role": "system", "content": text})
		}
	}

	if msgs, ok := req["messages"].([]any); ok {
		for _, m := range msgs {
			mm, ok := m.(map[string]any)
			if !ok {
				continue
			}
			role, _ := mm["role"].(string)
			translated, err := translateAnthropicMessage(role, mm["content"])
			if err != nil {
				return nil, nil, err
			}
			oaiMessages = append(oaiMessages, translated...)
		}
	}
	oaiMessages = demoteOrphanToolResults(oaiMessages)

	out := map[string]any{
		"model":    targetModel,
		"messages": oaiMessages,
	}
	for _, k := range []string{"max_tokens", "temperature", "top_p"} {
		if v, ok := req[k]; ok {
			out[k] = v
		}
	}
	if v, ok := req["stop_sequences"]; ok {
		out["stop"] = v
	}
	stream, _ := req["stream"].(bool)
	out["stream"] = stream
	if stream {
		// Without this, many OpenAI-compatible servers omit token usage
		// from streaming responses entirely, breaking the cost-metrics
		// feature (writeMetric in router.go).
		out["stream_options"] = map[string]any{"include_usage": true}
	}

	var dropped []string
	if tools, ok := req["tools"].([]any); ok && len(tools) > 0 {
		var oaiTools []map[string]any
		for _, t := range tools {
			tm, ok := t.(map[string]any)
			if !ok {
				continue
			}
			name, _ := tm["name"].(string)
			schema, ok := tm["input_schema"].(map[string]any)
			if !ok || name == "" {
				// Anthropic server tools -- web_search_20250305,
				// code_execution_20250522, the text_editor_* family --
				// are declared by name and "type" alone, with no
				// input_schema, because Anthropic's own API runs them.
				// OpenAI-compatible endpoints have no such concept:
				// Together rejects the whole request with
				//   400 Invalid JSON data: missing field `parameters`
				// for any function that omits it. Forwarding one with an
				// empty schema instead would be worse than dropping it --
				// the secondary would happily emit a tool_call for a tool
				// nothing downstream can execute.
				if name != "" {
					dropped = append(dropped, name)
				}
				continue
			}
			fn := map[string]any{"name": name, "parameters": normaliseToolSchema(schema)}
			if d, ok := tm["description"]; ok {
				fn["description"] = d
			}
			oaiTools = append(oaiTools, map[string]any{"type": "function", "function": fn})
		}
		if len(oaiTools) > 0 {
			out["tools"] = oaiTools
		}
	}
	// tool_choice without tools is a 400 of its own on several
	// OpenAI-compatible endpoints, and "required" with an empty tool list
	// is unsatisfiable by construction.
	if tc, ok := req["tool_choice"]; ok && out["tools"] != nil {
		out["tool_choice"] = translateToolChoice(tc)
	}

	b, err := json.Marshal(out)
	return b, dropped, err
}

// demoteOrphanToolResults turns a tool message whose call is not in any
// earlier assistant message into plain user text. Claude Code sends some
// requests that begin mid-conversation with a tool_result and no tool_use
// (seen as "user[tool_result] system[text]"); Anthropic accepts them, but an
// OpenAI-compatible endpoint rejects the whole request -- Together returns
// 400 invalid_tool_messages -- which failed about half of the overflow
// requests in a 2026-09-29 test. The result's text is kept, labelled.
func demoteOrphanToolResults(msgs []map[string]any) []map[string]any {
	called := map[string]bool{}
	for i, m := range msgs {
		if calls, ok := m["tool_calls"].([]map[string]any); ok {
			for _, c := range calls {
				if id, _ := c["id"].(string); id != "" {
					called[id] = true
				}
			}
		}
		if m["role"] != "tool" {
			continue
		}
		if id, _ := m["tool_call_id"].(string); !called[id] {
			msgs[i] = map[string]any{"role": "user",
				"content": fmt.Sprintf("[Output of an earlier tool call (%s) whose request is not included here]\n%v", id, m["content"])}
		}
	}
	return msgs
}

// normaliseToolSchema returns a JSON Schema that an OpenAI-compatible
// endpoint will accept as a function's "parameters". Anthropic tolerates an
// input_schema with the "type" left implicit; strict validators do not, and
// a no-argument tool legitimately arrives as {} .
func normaliseToolSchema(schema map[string]any) map[string]any {
	if _, ok := schema["type"]; ok {
		return schema
	}
	out := make(map[string]any, len(schema)+1)
	for k, v := range schema {
		out[k] = v
	}
	out["type"] = "object"
	return out
}

func translateToolChoice(tc any) any {
	m, ok := tc.(map[string]any)
	if !ok {
		return "auto"
	}
	switch t, _ := m["type"].(string); t {
	case "any":
		return "required"
	case "none":
		return "none"
	case "tool":
		return map[string]any{"type": "function", "function": map[string]any{"name": m["name"]}}
	default: // "auto" or unrecognized
		return "auto"
	}
}

// flattenTextContent handles Anthropic's "content can be a string OR an
// array of content blocks" pattern by joining any text blocks together.
// Non-text blocks (images, etc.) are dropped -- see README "Roadmap" for
// why that's an accepted scope boundary.
func flattenTextContent(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		var sb strings.Builder
		for _, item := range v {
			block, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if t, _ := block["type"].(string); t == "text" {
				if txt, ok := block["text"].(string); ok {
					if sb.Len() > 0 {
						sb.WriteString("\n")
					}
					sb.WriteString(txt)
				}
			}
		}
		return sb.String()
	}
	return ""
}

// translateAnthropicMessage converts one Anthropic message into zero or
// more OpenAI messages. This isn't 1:1: a single Anthropic user-role
// message containing tool_result blocks must split into one OpenAI "tool"
// message PER block, since OpenAI represents tool results as sibling
// messages rather than nested content blocks.
func translateAnthropicMessage(role string, content any) ([]map[string]any, error) {
	if text, ok := content.(string); ok {
		return []map[string]any{{"role": role, "content": text}}, nil
	}

	blocks, ok := content.([]any)
	if !ok {
		return nil, fmt.Errorf("unsupported message content shape for role %q", role)
	}

	var out []map[string]any
	var textParts []string
	var toolCalls []map[string]any

	flushAssistant := func() {
		if len(textParts) == 0 && len(toolCalls) == 0 {
			return
		}
		msg := map[string]any{"role": "assistant"}
		if len(textParts) > 0 {
			msg["content"] = strings.Join(textParts, "\n")
		} else {
			msg["content"] = nil
		}
		if len(toolCalls) > 0 {
			msg["tool_calls"] = toolCalls
		}
		out = append(out, msg)
		textParts, toolCalls = nil, nil
	}

	for _, item := range blocks {
		block, ok := item.(map[string]any)
		if !ok {
			continue
		}
		switch t, _ := block["type"].(string); t {
		case "text":
			txt, _ := block["text"].(string)
			if role == "assistant" {
				textParts = append(textParts, txt)
			} else {
				out = append(out, map[string]any{"role": role, "content": txt})
			}
		case "tool_use":
			args, err := json.Marshal(block["input"])
			if err != nil {
				return nil, fmt.Errorf("tool_use input is not serializable: %w", err)
			}
			id, _ := block["id"].(string)
			name, _ := block["name"].(string)
			toolCalls = append(toolCalls, map[string]any{
				"id":   id,
				"type": "function",
				"function": map[string]any{
					"name":      name,
					"arguments": string(args),
				},
			})
		case "tool_result":
			toolUseID, _ := block["tool_use_id"].(string)
			out = append(out, map[string]any{
				"role":         "tool",
				"tool_call_id": toolUseID,
				"content":      flattenTextContent(block["content"]),
			})
		case "thinking", "redacted_thinking", "image":
			// Dropped: no meaningful equivalent on a generic
			// OpenAI-compatible endpoint (README "Roadmap" scope note).
		}
	}
	if role == "assistant" {
		flushAssistant()
	}
	return out, nil
}

// --- response translation: OpenAI chat-completions -> Anthropic Messages ---

func mapFinishReason(r string) string {
	switch r {
	case "length":
		return "max_tokens"
	case "tool_calls":
		return "tool_use"
	default: // "stop", "content_filter", or anything unrecognized
		return "end_turn"
	}
}

type openaiToolCall struct {
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// maxUnstreamedReplyBytes bounds a secondary's reply that is not streamed.
// The largest output a model gives is a few hundred thousand tokens, a
// megabyte or two of JSON; nothing legitimate is near this.
const maxUnstreamedReplyBytes = 32 * 1024 * 1024

func translateOpenAINonStream(w http.ResponseWriter, body io.Reader, model string) (tokenUsage, error) {
	// The whole reply is held to be translated, so it has a bound: one byte
	// past it is read to tell a reply at the limit from one over it. The
	// error is logged by forward and answered as a 502.
	raw, err := io.ReadAll(io.LimitReader(body, maxUnstreamedReplyBytes+1))
	if err != nil {
		return tokenUsage{}, err
	}
	if len(raw) > maxUnstreamedReplyBytes {
		return tokenUsage{}, fmt.Errorf("upstream response is over the %dMB limit for a reply that is not streamed", maxUnstreamedReplyBytes>>20)
	}
	var resp struct {
		Choices []struct {
			Message struct {
				Content   string           `json:"content"`
				ToolCalls []openaiToolCall `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage openaiUsage `json:"usage"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return tokenUsage{}, fmt.Errorf("upstream response is not valid JSON")
	}
	if len(resp.Choices) == 0 {
		return tokenUsage{}, fmt.Errorf("upstream response has no choices")
	}
	choice := resp.Choices[0]

	var content []map[string]any
	if choice.Message.Content != "" {
		content = append(content, map[string]any{"type": "text", "text": choice.Message.Content})
	}
	for _, tc := range choice.Message.ToolCalls {
		var input any
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &input); err != nil {
			input = map[string]any{}
		}
		content = append(content, map[string]any{
			"type": "tool_use", "id": tc.ID, "name": tc.Function.Name, "input": input,
		})
	}
	if content == nil {
		content = []map[string]any{}
	}

	out := map[string]any{
		"id": "msg_" + newRequestID(), "type": "message", "role": "assistant", "model": model,
		"content": content, "stop_reason": mapFinishReason(choice.FinishReason), "stop_sequence": nil,
		"usage": resp.Usage.tokens().anthropicUsage(),
	}
	b, err := json.Marshal(out)
	if err != nil {
		return tokenUsage{}, err
	}
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
	return resp.Usage.tokens(), nil
}

// openaiUsage is the usage block of an OpenAI-compatible response. The
// standard place for the cached share of the prompt is
// prompt_tokens_details.cached_tokens; some servers put cached_tokens at the
// top level instead, so both are read.
type openaiUsage struct {
	PromptTokens        int64 `json:"prompt_tokens"`
	CompletionTokens    int64 `json:"completion_tokens"`
	CachedTokens        int64 `json:"cached_tokens"`
	PromptTokensDetails struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

// tokens converts to Anthropic semantics. OpenAI's prompt_tokens INCLUDES
// the cached tokens; Anthropic's input_tokens excludes them, so the cached
// share is moved out of input and into cacheRead.
func (u openaiUsage) tokens() tokenUsage {
	cached := u.PromptTokensDetails.CachedTokens
	if cached == 0 {
		cached = u.CachedTokens
	}
	if cached > u.PromptTokens {
		cached = u.PromptTokens
	}
	return tokenUsage{input: u.PromptTokens - cached, output: u.CompletionTokens, cacheRead: cached}
}

// anthropicUsage is the usage block written back to the client, so Claude
// Code's transcript records the cached share the way it would from Anthropic.
func (t tokenUsage) anthropicUsage() map[string]any {
	return map[string]any{"input_tokens": t.input, "output_tokens": t.output, "cache_read_input_tokens": t.cacheRead}
}

type openaiStreamChunk struct {
	Choices []struct {
		Delta struct {
			Content   *string `json:"content"`
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *openaiUsage `json:"usage"`
}

// translateOpenAIStream reads OpenAI SSE chunks and writes an equivalent
// Anthropic SSE event sequence, flushing after every write so the client
// sees real streaming rather than a buffered response.
//
// Content-block lifecycle: a text block and each parallel tool-call block
// each get exactly one content_block_start, opened on first appearance and
// kept open (never closed mid-stream) until the very end, where every open
// block is closed in the order it was opened, right before message_delta.
// This is deliberate, not a simplification: OpenAI's protocol never signals
// "this specific tool call is now finished" mid-stream -- only the overall
// finish_reason signals the end -- so there is no earlier point at which
// closing a block would be more correct, and closing eagerly on an
// index transition risks emitting a delta for an already-closed block if
// two tool calls' argument chunks interleave.
func translateOpenAIStream(w http.ResponseWriter, body io.Reader, model string) (tokenUsage, error) {
	w.Header().Set("content-type", "text/event-stream")
	w.Header().Set("cache-control", "no-cache")
	w.WriteHeader(http.StatusOK)
	fl, _ := w.(http.Flusher)

	msgID := "msg_" + newRequestID()
	writeEvent := func(event string, data map[string]any) {
		b, _ := json.Marshal(data)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
		if fl != nil {
			fl.Flush()
		}
	}

	started := false
	ensureStarted := func() {
		if started {
			return
		}
		started = true
		writeEvent("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id": msgID, "type": "message", "role": "assistant", "model": model,
				"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
				"usage": map[string]any{"input_tokens": 0, "output_tokens": 0},
			},
		})
	}

	nextIndex := 0
	textBlockIndex := -1
	toolBlockIndex := map[int]int{} // OpenAI tool-call index -> Anthropic content-block index
	var openIndices []int

	var tok tokenUsage
	stopReason := "end_turn"
	// Whether the upstream said it was done ([DONE] or a finish_reason). A
	// stream that stops without either broke mid-reply.
	finished := false

	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		raw := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if raw == "" {
			continue
		}
		if raw == "[DONE]" {
			finished = true
			break
		}
		var chunk openaiStreamChunk
		if json.Unmarshal([]byte(raw), &chunk) != nil {
			continue // tolerate a malformed/unrecognized line rather than aborting the whole stream
		}
		if chunk.Usage != nil {
			tok = chunk.Usage.tokens()
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		choice := chunk.Choices[0]
		ensureStarted()

		if choice.Delta.Content != nil && *choice.Delta.Content != "" {
			if textBlockIndex == -1 {
				textBlockIndex = nextIndex
				nextIndex++
				openIndices = append(openIndices, textBlockIndex)
				writeEvent("content_block_start", map[string]any{
					"type": "content_block_start", "index": textBlockIndex,
					"content_block": map[string]any{"type": "text", "text": ""},
				})
			}
			writeEvent("content_block_delta", map[string]any{
				"type": "content_block_delta", "index": textBlockIndex,
				"delta": map[string]any{"type": "text_delta", "text": *choice.Delta.Content},
			})
		}

		for _, tc := range choice.Delta.ToolCalls {
			idx, seen := toolBlockIndex[tc.Index]
			if !seen {
				idx = nextIndex
				nextIndex++
				toolBlockIndex[tc.Index] = idx
				openIndices = append(openIndices, idx)
				writeEvent("content_block_start", map[string]any{
					"type": "content_block_start", "index": idx,
					"content_block": map[string]any{"type": "tool_use", "id": tc.ID, "name": tc.Function.Name, "input": map[string]any{}},
				})
			}
			if tc.Function.Arguments != "" {
				writeEvent("content_block_delta", map[string]any{
					"type": "content_block_delta", "index": idx,
					"delta": map[string]any{"type": "input_json_delta", "partial_json": tc.Function.Arguments},
				})
			}
		}

		if choice.FinishReason != nil && *choice.FinishReason != "" {
			stopReason = mapFinishReason(*choice.FinishReason)
			finished = true
		}
	}
	err := sc.Err()
	if err == nil && !finished {
		err = errors.New("the stream ended before the reply finished")
	}
	if err != nil {
		// The status line went out long ago, so the stream itself carries
		// the failure, as the Messages API does: an error event, after which
		// Claude Code reports an API error instead of keeping a reply cut
		// short as if it were whole. Until 2026-10-03 it just stopped.
		ensureStarted()
		writeEvent("error", map[string]any{"type": "error", "error": map[string]any{
			"type": "api_error", "message": "Claude Burst: the secondary's stream broke mid-reply (" + err.Error() + ")"}})
		return tok, err
	}

	ensureStarted() // guarantee a valid envelope even if the upstream produced no content chunks at all
	for _, idx := range openIndices {
		writeEvent("content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
	}
	// input_tokens has to be repeated here even though message_start already
	// carried a usage block. OpenAI only reports prompt_tokens in the FINAL
	// chunk, so message_start -- which must be written before any content can
	// stream -- can only ever say 0. The client keeps the message_start value
	// unless a later event overrides it, so omitting input_tokens here (as
	// this did until 2026-09-03) makes every secondary-served turn land in
	// ~/.claude/projects/*.jsonl with "input_tokens": 0. The gateway's own
	// metrics.jsonl had the real figure all along, so the two disagreed and
	// anything reading the transcript -- the ccusage panel's per-turn table,
	// most visibly -- showed a whole overflow window's turns as 0 tokens at
	// $0.00. Anthropic's real API also sends input_tokens in message_delta,
	// so this matches the protocol rather than working around the client.
	writeEvent("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": nil},
		"usage": tok.anthropicUsage(),
	})
	writeEvent("message_stop", map[string]any{"type": "message_stop"})
	return tok, nil
}
