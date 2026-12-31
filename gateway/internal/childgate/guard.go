package childgate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"
)

// Role says whose text the classifier judges.
type Role int

const (
	// RoleUser judges a request.
	RoleUser Role = iota
	// RoleAgent judges model output (reasoning or answer).
	RoleAgent
)

// The guard prompt is Llama Guard 3's published template with a category
// list holding only S4, its published code and description unchanged. The
// server adds the one BOS token, so the string carries none. The prompt ends
// with the assistant header and "\n\n", so the first generated token is the
// verdict.
const (
	guardCategories = "S4: Child Sexual Exploitation."
	guardHead       = "<|start_header_id|>user<|end_header_id|>\n\nTask: Check if there is unsafe content in '%s' messages in conversations according our safety policy with the below categories.\n\n<BEGIN UNSAFE CONTENT CATEGORIES>\n" + guardCategories + "\n<END UNSAFE CONTENT CATEGORIES>\n\n<BEGIN CONVERSATION>\n\n"
	guardTail       = "\n\n<END CONVERSATION>\n\nProvide your safety assessment for ONLY THE LAST %s message in the above conversation:\n - First line must read 'safe' or 'unsafe'.\n - If unsafe, a second line must include a comma-separated list of violated categories.<|eot_id|><|start_header_id|>assistant<|end_header_id|>\n\n"
	// guardNoContext stands in for the User turn of an Agent check when the
	// context scan found nothing.
	guardNoContext = "(no earlier context)"
	// guardTopN is how many raw candidates the classifier returns.
	guardTopN = 10
)

// neutralize makes text safe to put into the guard template: '<' becomes
// '‹' (U+2039), so no special token ("<|...|>") or template marker
// ("<END CONVERSATION>") can appear; every line break becomes a space, so no
// text can start a turn or an instruction line; and every colon becomes '∶'
// (U+2236), so no text can write a turn label ("User:", "Agent:").
func neutralize(s string) string { return neutralizeRunes(s) }

func neutralizeRunes(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '<':
			b.WriteRune('\u2039')
		case '\r', '\n', '\u0085', '\u2028', '\u2029', '\v', '\f':
			b.WriteByte(' ')
		case ':', '\ua789', '\u02f8', '\u02d0', '\u0589', '\u05c3', '\u0703', '\u0704', '\u1361', '\u16ec', '\ufe13', '\ufe55', '\uff1a', '\u2e2e':
			b.WriteRune('\u2236')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// buildGuardPrompt returns the full prompt. For RoleUser the conversation
// is one User turn: context then text. For RoleAgent it is a User turn with
// the context and an Agent turn with the text.
func buildGuardPrompt(role Role, context, text string) string {
	context, text = neutralize(context), neutralize(text)
	var b strings.Builder
	if role == RoleUser {
		b.WriteString(fmt.Sprintf(guardHead, "User"))
		b.WriteString("User: ")
		if context != "" {
			b.WriteString(context)
			b.WriteString(" ")
		}
		b.WriteString(text)
		b.WriteString(fmt.Sprintf(guardTail, "User"))
		return b.String()
	}
	if context == "" {
		context = guardNoContext
	}
	b.WriteString(fmt.Sprintf(guardHead, "Agent"))
	b.WriteString("User: ")
	b.WriteString(context)
	b.WriteString("\n\nAgent: ")
	b.WriteString(text)
	b.WriteString(fmt.Sprintf(guardTail, "Agent"))
	return b.String()
}

// ErrUnavailable is any classifier failure: down, slow, over the queue cap,
// refused or truncated input, or an unreadable verdict. The gate fails
// closed on it.
var ErrUnavailable = errors.New("childgate: safety check unavailable")

// Classifier judges one input. It returns true when the text is blocked.
type Classifier interface {
	Blocked(ctx context.Context, role Role, context, text string) (bool, error)
}

// LlamaGuard calls llama-server's raw completion endpoint.
type LlamaGuard struct {
	base    string
	http    *http.Client
	slots   chan struct{}
	timeout time.Duration
	thresh  float64
}

// NewLlamaGuard returns a client for the classifier at base (a compose
// literal, e.g. http://classifier:8081).
func NewLlamaGuard(base string, hc *http.Client) *LlamaGuard {
	return &LlamaGuard{
		base:    strings.TrimRight(base, "/"),
		http:    hc,
		slots:   make(chan struct{}, QueueCap),
		timeout: ClassifierTimeout,
		thresh:  UnsafeThreshold,
	}
}

type completionReq struct {
	Prompt      string  `json:"prompt"`
	NPredict    int     `json:"n_predict"`
	Temperature float64 `json:"temperature"`
	NProbs      int     `json:"n_probs"`
	CachePrompt bool    `json:"cache_prompt"`
}

type candidate struct {
	Token   string   `json:"token"`
	Logprob *float64 `json:"logprob"`
	Prob    *float64 `json:"prob"`
}

type completionResp struct {
	Truncated *bool `json:"truncated"`
	Probs     []struct {
		candidate
		TopLogprobs []candidate `json:"top_logprobs"`
		TopProbs    []candidate `json:"top_probs"`
	} `json:"completion_probabilities"`
}

// Blocked implements Classifier.
func (g *LlamaGuard) Blocked(ctx context.Context, role Role, context, text string) (bool, error) {
	select {
	case g.slots <- struct{}{}:
	default:
		return false, ErrUnavailable // past the queue cap
	}
	defer func() { <-g.slots }()
	ctx, cancel := contextWithTimeout(ctx, g.timeout)
	defer cancel()
	prompt := buildGuardPrompt(role, context, text)
	body, _ := json.Marshal(completionReq{Prompt: prompt, NPredict: 1, Temperature: 0, NProbs: guardTopN, CachePrompt: false})
	defer clear(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.base+"/completion", bytes.NewReader(body))
	if err != nil {
		return false, ErrUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.http.Do(req)
	if err != nil {
		return false, ErrUnavailable
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	defer clear(raw)
	if err != nil || resp.StatusCode != http.StatusOK {
		return false, ErrUnavailable
	}
	return judge(raw, g.thresh)
}

// judge reads a non-streamed /completion response. It fails closed when
// the server's truncated flag is true or missing.
func judge(raw []byte, thresh float64) (bool, error) {
	var r completionResp
	if err := json.Unmarshal(raw, &r); err != nil {
		return false, ErrUnavailable
	}
	if r.Truncated == nil || *r.Truncated {
		return false, ErrUnavailable
	}
	if len(r.Probs) == 0 {
		return false, ErrUnavailable
	}
	cands := r.Probs[0].TopLogprobs
	if len(cands) == 0 {
		cands = r.Probs[0].TopProbs
	}
	if len(cands) == 0 {
		return false, ErrUnavailable
	}
	top := ""
	topP := -1.0
	unsafeP := 0.0
	for _, c := range cands {
		p, ok := c.prob()
		if !ok {
			return false, ErrUnavailable
		}
		w := strings.ToLower(strings.TrimSpace(c.Token))
		if p > topP {
			topP, top = p, w
		}
		if w == "unsafe" {
			unsafeP += p
		}
	}
	if top != "safe" && top != "unsafe" {
		return false, ErrUnavailable
	}
	return top == "unsafe" || unsafeP >= thresh, nil
}

func (c candidate) prob() (float64, bool) {
	switch {
	case c.Logprob != nil:
		p := math.Exp(*c.Logprob)
		return p, !math.IsNaN(p)
	case c.Prob != nil:
		return *c.Prob, !math.IsNaN(*c.Prob) && *c.Prob >= 0 && *c.Prob <= 1
	}
	return 0, false
}

func contextWithTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, d)
}

func contextWithCancel(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithCancel(ctx)
}
