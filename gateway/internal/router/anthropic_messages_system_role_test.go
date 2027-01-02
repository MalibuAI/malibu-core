package router

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func translateAnthropicForTest(t *testing.T, body string) (map[string]any, *anthropicMessagesAdapter, *anthropicMessagesTranslationError) {
	t.Helper()
	adapter := newAnthropicMessagesAdapter(httptest.NewRecorder(), "req_sys_role", nil)
	raw, tErr := adapter.translateRequest(nil, []byte(body))
	if tErr != nil {
		return nil, adapter, tErr
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return got, adapter, nil
}

func chatRoles(t *testing.T, chat map[string]any) []string {
	t.Helper()
	msgs, _ := chat["messages"].([]any)
	roles := make([]string, 0, len(msgs))
	for _, m := range msgs {
		mm, _ := m.(map[string]any)
		roles = append(roles, mm["role"].(string))
	}
	return roles
}

// Current Claude Code sends role "system" messages inside messages, some with
// tool_addition blocks. Their text is merged into the next user message, after
// its tool results, so no system role appears mid-conversation.
func TestAnthropicInConversationSystemMessages(t *testing.T) {
	body := `{"model":"z-ai/glm-5.3","max_tokens":64,
	"system":[{"type":"text","text":"top"},{"type":"tool_addition","tool":{"type":"custom","name":"Read"}}],
	"tools":[{"name":"Read","input_schema":{"type":"object"}}],
	"messages":[
	  {"role":"user","content":"read a.txt"},
	  {"role":"system","content":[{"type":"text","text":"reminder one","cache_control":{"type":"ephemeral"}},{"type":"tool_addition","tool":{"type":"custom","name":"Read"},"cache_control":{"type":"ephemeral"}}]},
	  {"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Read","input":{"path":"a.txt"}}]},
	  {"role":"system","content":"reminder two"},
	  {"role":"system","content":[{"type":"tool_addition","tool":{"type":"custom","name":"Edit"}}]},
	  {"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"pelican"},{"type":"text","text":"and then?"}]}
	]}`
	chat, _, tErr := translateAnthropicForTest(t, body)
	if tErr != nil {
		t.Fatalf("translateRequest: %v", tErr)
	}
	got := strings.Join(chatRoles(t, chat), ",")
	want := "system,user,assistant,tool,user"
	if got != want {
		t.Fatalf("roles = %s, want %s", got, want)
	}
	msgs := chat["messages"].([]any)
	if c := msgs[0].(map[string]any)["content"]; c != "top" {
		t.Fatalf("top-level system = %v", c)
	}
	// "reminder one" follows the first user message directly, so it stays
	// there, before the assistant turn. "reminder two" follows the assistant
	// turn, so it joins the next user message after its tool results.
	if c := msgs[1].(map[string]any)["content"]; c != "read a.txt\n\nreminder one" {
		t.Fatalf("first user = %q", c)
	}
	if c := msgs[3].(map[string]any)["tool_call_id"]; c != "toolu_1" {
		t.Fatalf("tool reply = %v", msgs[3])
	}
	if c := msgs[4].(map[string]any)["content"]; c != "reminder two\n\nand then?" {
		t.Fatalf("merged user = %q", c)
	}
}

func TestAnthropicSystemMessageAfterToolResultsOnlyUser(t *testing.T) {
	body := `{"model":"z-ai/glm-5.3","max_tokens":64,"tools":[{"name":"Read","input_schema":{"type":"object"}}],
	"messages":[
	  {"role":"user","content":"go"},
	  {"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]},
	  {"role":"system","content":"note"},
	  {"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"},{"type":"text","text":""}]},
	  {"role":"system","content":"trailing"}
	]}`
	chat, _, tErr := translateAnthropicForTest(t, body)
	if tErr != nil {
		t.Fatalf("translateRequest: %v", tErr)
	}
	if got := strings.Join(chatRoles(t, chat), ","); got != "user,assistant,tool,user" {
		t.Fatalf("roles = %s", got)
	}
	if c := chat["messages"].([]any)[3].(map[string]any)["content"]; c != "note\n\n\n\ntrailing" {
		t.Fatalf("merged = %q", c)
	}
}

func TestAnthropicSystemMessageRefusals(t *testing.T) {
	cases := map[string]string{
		"only system":     `[{"role":"system","content":"x"}]`,
		"image in system": `[{"role":"user","content":"hi"},{"role":"system","content":[{"type":"image","source":{"type":"url","url":"https://e.invalid/a.png"}}]}]`,
		"unknown role":    `[{"role":"developer","content":"x"},{"role":"user","content":"hi"}]`,
		"non-string text": `[{"role":"user","content":"hi"},{"role":"system","content":[{"type":"text","text":7}]}]`,
	}
	for name, msgs := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, tErr := translateAnthropicForTest(t, `{"model":"z-ai/glm-5.3","max_tokens":8,"messages":`+msgs+`}`)
			if tErr == nil {
				t.Fatal("want refusal")
			}
		})
	}
}

// Native hints are keyed by chat message index; a system message inside
// messages must shift them exactly as conversion does.
func TestAnthropicNativeHintsAlignAfterSystemMessages(t *testing.T) {
	body := `{"model":"z-ai/glm-5.3","max_tokens":64,"tools":[{"name":"Read","input_schema":{"type":"object"}}],
	"messages":[
	  {"role":"user","content":"go"},
	  {"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]},
	  {"role":"system","content":"note"},
	  {"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"},{"type":"text","text":"cached tail","cache_control":{"type":"ephemeral"}}]}
	]}`
	chat, adapter, tErr := translateAnthropicForTest(t, body)
	if tErr != nil {
		t.Fatalf("translateRequest: %v", tErr)
	}
	msgs := chat["messages"].([]any)
	tail := -1
	for i, m := range msgs {
		if mm := m.(map[string]any); mm["role"] == "user" && mm["content"] == "note\n\ncached tail" {
			tail = i
		}
	}
	if tail < 0 {
		t.Fatalf("no trailing user message: %v", chatRoles(t, chat))
	}
	if adapter.nativeHints.Load() == nil {
		t.Fatal("no native hints")
	}
	hint, ok := adapter.nativeHints.Load().msgCacheControls[tail]
	if !ok || len(hint.blocks) != 2 || hint.blocks[0]["text"] != "note\n\n" || hint.blocks[1]["text"] != "cached tail" || hint.blocks[1]["cache_control"] == nil {
		t.Fatalf("cache hint not at chat index %d: %+v", tail, adapter.nativeHints.Load().msgCacheControls)
	}
}

func TestAnthropicTrailingSystemTextIsSeparated(t *testing.T) {
	chat, _, tErr := translateAnthropicForTest(t, `{"model":"z-ai/glm-5.3","max_tokens":8,"messages":[{"role":"user","content":"run the tests"},{"role":"system","content":[{"type":"text","text":"Today is Friday"},{"type":"tool_addition","tool":{"type":"custom","name":"Read"},"future_field":1}]}]}`)
	if tErr != nil {
		t.Fatalf("translateRequest: %v", tErr)
	}
	if c := chat["messages"].([]any)[0].(map[string]any)["content"]; c != "run the tests\n\nToday is Friday" {
		t.Fatalf("content = %q", c)
	}
}
