package router

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

type routedCustomToolCallStreamState uint8

const (
	routedCustomToolStreamUnknown routedCustomToolCallStreamState = iota
	routedCustomToolStreamPassthrough
	routedCustomToolStreamEmulated
	routedCustomToolStreamFlushed
)

type routedCustomToolCallAccum struct {
	state   routedCustomToolCallStreamState
	id      string
	nameBuf strings.Builder
	args    strings.Builder
	pending []bufferedPendingToolCall
}

type bufferedPendingToolCall struct {
	entry     map[string]any
	byteCount int64
}

type routedCustomToolChoiceAccum struct {
	tools map[int]*routedCustomToolCallAccum
}

// routedCustomToolStreamFilter buffers only SSE tool_call deltas whose tool name
// resolves to an emulated custom tool (and un-named or ambiguous-prefix priming
// deltas until their full name settles), emitting completed tool calls as
// type="custom" right before the choice finish_reason or stream end while
// leaving text and standard function tools streaming untouched.
type routedCustomToolStreamFilter struct {
	emulated      map[string]bool
	maxBytes      int64
	bufferedBytes int64
	choices       map[int]*routedCustomToolChoiceAccum
	lastID        any
	lastModel     any
	lastCreated   any
}

func newRoutedCustomToolStreamFilter(emulated map[string]bool, maxBytes int64) *routedCustomToolStreamFilter {
	if len(emulated) == 0 {
		return nil
	}
	if maxBytes <= 0 {
		maxBytes = routedMaxStreamBytes
	}
	return &routedCustomToolStreamFilter{
		emulated: emulated,
		maxBytes: maxBytes,
		choices:  make(map[int]*routedCustomToolChoiceAccum),
	}
}

func rewriteEmulatedCustomToolHistoryInMessages(msgs []map[string]any) error {
	for _, msg := range msgs {
		tcs, ok := msg["tool_calls"].([]map[string]any)
		if !ok || len(tcs) == 0 {
			continue
		}
		for i, tc := range tcs {
			typ, _ := tc["type"].(string)
			rawCustom, hasCustom := tc["custom"]
			if !strings.EqualFold(strings.TrimSpace(typ), "custom") && !hasCustom {
				continue
			}
			custom, ok := rawCustom.(map[string]any)
			if !ok || custom == nil {
				return &routedClientRequestError{
					code:    "invalid_request",
					message: "custom tool call requires custom object",
				}
			}
			name, _ := custom["name"].(string)
			if strings.TrimSpace(name) == "" {
				return &routedClientRequestError{
					code:    "invalid_request",
					message: "custom tool call name is required",
				}
			}
			input, _ := custom["input"].(string)
			argsBytes, err := json.Marshal(map[string]string{"input": input})
			if err != nil {
				return err
			}
			rewritten := make(map[string]any, len(tc))
			for k, v := range tc {
				if k == "custom" || k == "function" || k == "type" {
					continue
				}
				rewritten[k] = v
			}
			rewritten["type"] = "function"
			rewritten["function"] = map[string]any{
				"name":      name,
				"arguments": string(argsBytes),
			}
			tcs[i] = rewritten
		}
	}
	return nil
}

func rewriteEmulatedCustomToolCallsInChoices(choices []map[string]any, emulatedCustomTools map[string]bool) {
	if len(emulatedCustomTools) == 0 {
		return
	}
	for _, choice := range choices {
		msg, ok := choice["message"].(map[string]any)
		if !ok || msg == nil {
			continue
		}
		tcs, ok := msg["tool_calls"].([]map[string]any)
		if !ok || len(tcs) == 0 {
			continue
		}
		for _, tc := range tcs {
			typ, _ := tc["type"].(string)
			if typ != "" && typ != "function" {
				continue
			}
			fn, ok := tc["function"].(map[string]any)
			if !ok || fn == nil {
				continue
			}
			name, _ := fn["name"].(string)
			if !emulatedCustomTools[name] {
				continue
			}
			args, _ := fn["arguments"].(string)
			tc["type"] = "custom"
			tc["custom"] = map[string]any{
				"name":  name,
				"input": responsesCustomToolInput(args),
			}
			delete(tc, "function")
		}
	}
}

func (f *routedCustomToolStreamFilter) choiceAccum(idx int) *routedCustomToolChoiceAccum {
	c, ok := f.choices[idx]
	if !ok {
		c = &routedCustomToolChoiceAccum{
			tools: make(map[int]*routedCustomToolCallAccum),
		}
		f.choices[idx] = c
	}
	return c
}

func (c *routedCustomToolChoiceAccum) toolAccum(idx int) *routedCustomToolCallAccum {
	t, ok := c.tools[idx]
	if !ok {
		t = &routedCustomToolCallAccum{}
		c.tools[idx] = t
	}
	return t
}

func (f *routedCustomToolStreamFilter) accountBuffered(delta int64) error {
	f.bufferedBytes += delta
	if f.bufferedBytes < 0 {
		f.bufferedBytes = 0
	}
	if f.bufferedBytes > f.maxBytes {
		return errRoutedStreamByteCap
	}
	return nil
}

func (f *routedCustomToolStreamFilter) hasEmulatedPrefix(candidate string) bool {
	if candidate == "" {
		return len(f.emulated) > 0
	}
	for emul := range f.emulated {
		if strings.HasPrefix(emul, candidate) {
			return true
		}
	}
	return false
}

func (f *routedCustomToolStreamFilter) marshalChoiceDeltaChunk(choiceIdx int, delta map[string]any) ([]byte, error) {
	chunk := map[string]any{
		"object": "chat.completion.chunk",
		"choices": []any{
			map[string]any{
				"index":         choiceIdx,
				"delta":         delta,
				"finish_reason": nil,
			},
		},
	}
	if f.lastID != nil {
		chunk["id"] = f.lastID
	}
	if f.lastModel != nil {
		chunk["model"] = f.lastModel
	}
	if f.lastCreated != nil {
		chunk["created"] = f.lastCreated
	}
	return json.Marshal(chunk)
}

func (f *routedCustomToolStreamFilter) marshalDeltaChunk(choiceIdx int, toolCalls []any) ([]byte, error) {
	return f.marshalChoiceDeltaChunk(choiceIdx, map[string]any{"tool_calls": toolCalls})
}

func (f *routedCustomToolStreamFilter) flushPendingToPreChunks(choiceIdx int, accum *routedCustomToolCallAccum, preChunks *[][]byte) error {
	for _, pend := range accum.pending {
		_ = f.accountBuffered(-pend.byteCount)
		pendBytes, err := f.marshalDeltaChunk(choiceIdx, []any{pend.entry})
		if err != nil {
			return err
		}
		*preChunks = append(*preChunks, pendBytes)
	}
	accum.pending = nil
	return nil
}

func (f *routedCustomToolStreamFilter) transitionUnknownToEmulated(accum *routedCustomToolCallAccum) error {
	accum.state = routedCustomToolStreamEmulated
	for _, pend := range accum.pending {
		_ = f.accountBuffered(-pend.byteCount)
		if fnP, ok := pend.entry["function"].(map[string]any); ok && fnP != nil {
			if aP, _ := fnP["arguments"].(string); aP != "" {
				if err := f.accountBuffered(int64(len(aP))); err != nil {
					return err
				}
				accum.args.WriteString(aP)
			}
		}
	}
	accum.pending = nil
	return nil
}

func (f *routedCustomToolStreamFilter) ProcessChunk(rawChunk []byte) ([][]byte, error) {
	if f == nil || len(rawChunk) == 0 {
		return [][]byte{rawChunk}, nil
	}
	var chunk map[string]any
	if err := json.Unmarshal(rawChunk, &chunk); err != nil {
		return nil, err
	}
	if v, ok := chunk["id"]; ok && v != nil {
		f.lastID = v
	}
	if v, ok := chunk["model"]; ok && v != nil {
		f.lastModel = v
	}
	if v, ok := chunk["created"]; ok && v != nil {
		f.lastCreated = v
	}

	rawChoices, _ := chunk["choices"].([]any)
	if len(rawChoices) == 0 {
		if _, hasUsage := chunk["usage"]; hasUsage {
			flushed, err := f.Flush()
			if err != nil {
				return nil, err
			}
			if len(flushed) > 0 {
				return append(flushed, rawChunk), nil
			}
		}
		return [][]byte{rawChunk}, nil
	}

	var preChunks [][]byte
	mutatedChunk := false
	keepAnyChoiceData := false

	for _, cAny := range rawChoices {
		cMap, ok := cAny.(map[string]any)
		if !ok || cMap == nil {
			keepAnyChoiceData = true
			continue
		}
		choiceIdx := jsonIntOrDefault(cMap["index"], 0)
		choiceSt := f.choiceAccum(choiceIdx)
		finishReason, _ := cMap["finish_reason"].(string)
		hasFinish := strings.TrimSpace(finishReason) != ""

		delta, _ := cMap["delta"].(map[string]any)
		if delta != nil {
			if rawTCs, hasTC := delta["tool_calls"].([]any); hasTC {
				keptTCs := make([]any, 0, len(rawTCs))
				for _, tAny := range rawTCs {
					tcMap, ok := tAny.(map[string]any)
					if !ok || tcMap == nil {
						keptTCs = append(keptTCs, tAny)
						continue
					}
					tcIdx := jsonIntOrDefault(tcMap["index"], 0)
					accum := choiceSt.toolAccum(tcIdx)
					if id, _ := tcMap["id"].(string); id != "" && accum.id == "" {
						accum.id = id
					}
					typ, _ := tcMap["type"].(string)
					_, hasCustomField := tcMap["custom"]
					if accum.state == routedCustomToolStreamUnknown && (strings.EqualFold(strings.TrimSpace(typ), "custom") || hasCustomField) {
						accum.state = routedCustomToolStreamPassthrough
						if err := f.flushPendingToPreChunks(choiceIdx, accum, &preChunks); err != nil {
							return nil, err
						}
					}
					var nameDelta, argDelta string
					if fn, ok := tcMap["function"].(map[string]any); ok && fn != nil {
						nameDelta, _ = fn["name"].(string)
						argDelta, _ = fn["arguments"].(string)
					}

					if accum.state == routedCustomToolStreamUnknown {
						if nameDelta != "" {
							accum.nameBuf.WriteString(nameDelta)
						}
						nameNow := accum.nameBuf.String()
						if nameNow != "" {
							// Name is resolved only once arguments begin or when no emulated name shares
							// the prefix (for emulated tools, wait for argDelta != "" so a normal function
							// tool whose name starts with an emulated tool name is not misclassified).
							if f.emulated[nameNow] && argDelta != "" {
								if err := f.transitionUnknownToEmulated(accum); err != nil {
									return nil, err
								}
							} else if !f.emulated[nameNow] && (argDelta != "" || !f.hasEmulatedPrefix(nameNow)) {
								accum.state = routedCustomToolStreamPassthrough
								if err := f.flushPendingToPreChunks(choiceIdx, accum, &preChunks); err != nil {
									return nil, err
								}
							}
						}
					}

					switch accum.state {
					case routedCustomToolStreamUnknown:
						mutatedChunk = true
						pendingBytes := int64(len(nameDelta) + len(argDelta) + len(accum.id) + len(typ) + 32)
						if err := f.accountBuffered(pendingBytes); err != nil {
							return nil, err
						}
						accum.pending = append(accum.pending, bufferedPendingToolCall{
							entry:     tcMap,
							byteCount: pendingBytes,
						})
					case routedCustomToolStreamPassthrough:
						keptTCs = append(keptTCs, tcMap)
					case routedCustomToolStreamEmulated:
						mutatedChunk = true
						if argDelta != "" {
							if err := f.accountBuffered(int64(len(argDelta))); err != nil {
								return nil, err
							}
							accum.args.WriteString(argDelta)
						}
					case routedCustomToolStreamFlushed:
						keptTCs = append(keptTCs, tcMap)
					}
				}
				if len(keptTCs) == 0 {
					delete(delta, "tool_calls")
				} else {
					delta["tool_calls"] = keptTCs
				}
			}
			if len(delta) > 0 {
				keepAnyChoiceData = true
			}
		}
		if cLP, hasLP := cMap["logprobs"]; hasLP && cLP != nil {
			keepAnyChoiceData = true
		}
		if hasFinish {
			keepAnyChoiceData = true
			flushedChunk, err := f.buildChoiceFlushChunk(choiceIdx, choiceSt)
			if err != nil {
				return nil, err
			}
			if flushedChunk != nil {
				// Preserve chronological order when finish_reason shares a chunk
				// with role/content/reasoning/passthrough deltas: emit non-custom
				// deltas first, then the flushed custom tool calls, then finish_reason.
				if delta != nil && len(delta) > 0 {
					deltaCopy := make(map[string]any, len(delta))
					for k, v := range delta {
						deltaCopy[k] = v
					}
					deltaPreChunk, err := f.marshalChoiceDeltaChunk(choiceIdx, deltaCopy)
					if err != nil {
						return nil, err
					}
					if cLP, hasLP := cMap["logprobs"]; hasLP && cLP != nil {
						var preObj map[string]any
						if uErr := json.Unmarshal(deltaPreChunk, &preObj); uErr == nil {
							if preChoices, ok := preObj["choices"].([]any); ok && len(preChoices) == 1 {
								if pc, ok := preChoices[0].(map[string]any); ok {
									pc["logprobs"] = cLP
									if reEnc, mErr := json.Marshal(preObj); mErr == nil {
										deltaPreChunk = reEnc
										delete(cMap, "logprobs")
									}
								}
							}
						}
					}
					preChunks = append(preChunks, deltaPreChunk)
					cMap["delta"] = map[string]any{}
					mutatedChunk = true
				}
				preChunks = append(preChunks, flushedChunk)
			}
		}
	}

	if _, hasUsage := chunk["usage"]; hasUsage {
		keepAnyChoiceData = true
	}

	if !mutatedChunk && len(preChunks) == 0 {
		return [][]byte{rawChunk}, nil
	}

	out := make([][]byte, 0, len(preChunks)+1)
	out = append(out, preChunks...)
	if keepAnyChoiceData {
		encoded, err := json.Marshal(chunk)
		if err != nil {
			return nil, err
		}
		out = append(out, encoded)
	}
	return out, nil
}

// Flush emits any completed or pending custom tool calls that did not already
// flush via a finish_reason chunk (for instance when upstream closes at [DONE]
// or over output cap without an explicit terminal finish_reason delta).
func (f *routedCustomToolStreamFilter) Flush() ([][]byte, error) {
	if f == nil || len(f.choices) == 0 {
		return nil, nil
	}
	choiceIdxs := make([]int, 0, len(f.choices))
	for idx := range f.choices {
		choiceIdxs = append(choiceIdxs, idx)
	}
	sort.Ints(choiceIdxs)
	var out [][]byte
	for _, choiceIdx := range choiceIdxs {
		ch := f.choices[choiceIdx]
		chunkBytes, err := f.buildChoiceFlushChunk(choiceIdx, ch)
		if err != nil {
			return nil, err
		}
		if chunkBytes != nil {
			out = append(out, chunkBytes)
		}
	}
	return out, nil
}

func (f *routedCustomToolStreamFilter) buildChoiceFlushChunk(choiceIdx int, choiceSt *routedCustomToolChoiceAccum) ([]byte, error) {
	if choiceSt == nil || len(choiceSt.tools) == 0 {
		return nil, nil
	}
	toolIdxs := make([]int, 0, len(choiceSt.tools))
	for idx := range choiceSt.tools {
		toolIdxs = append(toolIdxs, idx)
	}
	sort.Ints(toolIdxs)

	emittedTCs := make([]any, 0, len(toolIdxs))
	for _, tcIdx := range toolIdxs {
		accum := choiceSt.tools[tcIdx]
		if accum.state == routedCustomToolStreamUnknown && f.emulated[accum.nameBuf.String()] {
			if err := f.transitionUnknownToEmulated(accum); err != nil {
				return nil, err
			}
		}
		switch accum.state {
		case routedCustomToolStreamUnknown:
			for _, pend := range accum.pending {
				_ = f.accountBuffered(-pend.byteCount)
				emittedTCs = append(emittedTCs, pend.entry)
			}
			accum.pending = nil
			accum.state = routedCustomToolStreamFlushed
		case routedCustomToolStreamEmulated:
			rawArgs := accum.args.String()
			_ = f.accountBuffered(-int64(len(rawArgs)))
			callID := strings.TrimSpace(accum.id)
			if callID == "" {
				callID = fmt.Sprintf("call_custom_%d_%d", choiceIdx, tcIdx)
			}
			emittedTCs = append(emittedTCs, map[string]any{
				"index": tcIdx,
				"id":    callID,
				"type":  "custom",
				"custom": map[string]any{
					"name":  accum.nameBuf.String(),
					"input": responsesCustomToolInput(rawArgs),
				},
			})
			accum.args.Reset()
			accum.state = routedCustomToolStreamFlushed
		}
	}
	if len(emittedTCs) == 0 {
		return nil, nil
	}
	return f.marshalDeltaChunk(choiceIdx, emittedTCs)
}

func jsonIntOrDefault(raw any, fallback int) int {
	switch v := raw.(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n)
		}
	}
	return fallback
}
