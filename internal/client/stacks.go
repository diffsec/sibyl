package client

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/diffsec/sibyl/internal/models"
	"github.com/diffsec/sibyl/internal/stacks"
)

// StackFit is one stack of GET /stacks, with the result of its fit.
type StackFit struct {
	Name    string           `json:"name"`
	Stack   stacks.Stack     `json:"stack"`
	Members []StackMemberFit `json:"members"`
	GPUs    []StackGPU       `json:"gpus,omitempty"`
	ChatCtx int              `json:"chat_ctx,omitempty"`
	Fits    bool             `json:"fits"`
	Error   string           `json:"error,omitempty"`
	Notes   []string         `json:"notes,omitempty"`
}

// StackMemberFit is one member of a stack, with its GPUs and memory.
type StackMemberFit struct {
	stacks.Member
	Slots    int   `json:"slots"`
	GPUs     []int `json:"gpus,omitempty"`
	Bytes    int64 `json:"bytes,omitempty"`
	Measured bool  `json:"measured,omitempty"`
}

// StackGPU is the memory of one GPU in a stack fit.
type StackGPU struct {
	Index     int   `json:"index"`
	Total     int64 `json:"total_bytes"`
	Embedding int64 `json:"embedding_bytes"`
	Voice     int64 `json:"voice_bytes"`
	Chat      int64 `json:"chat_bytes"`
}

// Free is the memory of the GPU that the stack leaves.
func (g StackGPU) Free() int64 { return max(g.Total-g.Embedding-g.Voice-g.Chat, 0) }

// CtxLine sums up the context of the chat model against min_ctx.
func (f StackFit) CtxLine() string {
	if f.ChatCtx == 0 {
		return ""
	}
	s := fmt.Sprintf("chat context %d tokens", f.ChatCtx)
	if f.Stack.MinCtx > 0 {
		s += fmt.Sprintf(" (min_ctx %d)", f.Stack.MinCtx)
	}
	if len(f.Members) > 0 && f.Members[0].Slots > 1 {
		s += fmt.Sprintf(" per request · %d slots", f.Members[0].Slots)
	}
	return s
}

// SlotLabel distinguishes a stack override from the inherited model setting.
func (m StackMemberFit) SlotLabel() string {
	if m.Slots == 0 {
		return "engine default"
	}
	label := fmt.Sprintf("%d slots", m.Slots)
	if m.Slots == 1 {
		label = "1 slot"
	}
	if m.Parallel == 0 {
		label += " (inherited)"
	}
	return label
}

// Line describes one member: its role, its model, its GPUs and memory.
func (m StackMemberFit) Line() string {
	role := m.Role
	if m.Voice != "" {
		role += " " + m.Voice
	}
	s := fmt.Sprintf("%-18s %s", role, m.Model)
	if m.Speaker != "" {
		s += " · speaker " + m.Speaker
	}
	if len(m.GPUs) > 0 {
		gpus := make([]string, len(m.GPUs))
		for i, g := range m.GPUs {
			gpus[i] = fmt.Sprint(g)
		}
		s += fmt.Sprintf(" · GPU %s · %.1f GiB", strings.Join(gpus, ","), float64(m.Bytes)/(1<<30))
		if !m.Measured {
			s += " estimated"
		}
	}
	return s + " · " + m.SlotLabel()
}

// VoiceClip is one reference clip of GET /voices.
type VoiceClip struct {
	Name    string   `json:"name"`
	Format  string   `json:"format"`
	Bytes   int64    `json:"bytes"`
	Seconds float64  `json:"seconds"`
	UsedBy  []string `json:"used_by,omitempty"`
}

// Stacks lists the stacks with their fits.
func (c *Client) Stacks(ctx context.Context) ([]StackFit, error) {
	var out []StackFit
	return out, c.do(ctx, http.MethodGet, "/stacks", nil, &out)
}

// FitStack runs the fit of a stack and saves nothing.
func (c *Client) FitStack(ctx context.Context, name string, st stacks.Stack) (StackFit, error) {
	var out StackFit
	return out, c.do(ctx, http.MethodPost, "/stacks/"+url.PathEscape(name)+"/fit", st, &out)
}

// SetStack saves a stack and applies. It fails with the reason when the
// fit fails.
func (c *Client) SetStack(ctx context.Context, name string, st stacks.Stack) (ApplyResult, error) {
	var r ApplyResult
	return r, c.do(ctx, http.MethodPut, "/stacks/"+url.PathEscape(name), st, &r)
}

// DeleteStack removes a stack.
func (c *Client) DeleteStack(ctx context.Context, name string) (ApplyResult, error) {
	var r ApplyResult
	return r, c.do(ctx, http.MethodDelete, "/stacks/"+url.PathEscape(name), nil, &r)
}

// LoadStack loads every member of a stack in the background.
func (c *Client) LoadStack(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodPost, "/stacks/"+url.PathEscape(name)+"/load", nil, nil)
}

// Voices lists the reference clips.
func (c *Client) Voices(ctx context.Context) ([]VoiceClip, error) {
	var out []VoiceClip
	return out, c.do(ctx, http.MethodGet, "/voices", nil, &out)
}

// SetVoice stores a WAV or MP3 reference clip.
func (c *Client) SetVoice(ctx context.Context, name string, clip []byte) (VoiceClip, error) {
	var out VoiceClip
	return out, c.do(ctx, http.MethodPut, "/voices/"+url.PathEscape(name), rawBody(clip), &out)
}

// DeleteVoice deletes a reference clip.
func (c *Client) DeleteVoice(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, "/voices/"+url.PathEscape(name), nil, nil)
}

// FormatVoices writes the speech voices as the TUI form takes them:
// name=model@speaker:slots, one voice to a comma.
func FormatVoices(vs []stacks.Voice) string {
	parts := make([]string, len(vs))
	for i, v := range vs {
		parts[i] = v.Name + "=" + v.Model
		if v.Speaker != "" {
			parts[i] += "@" + v.Speaker
		}
		if v.Parallel != 0 {
			parts[i] += ":" + strconv.Itoa(v.Parallel)
		}
	}
	return strings.Join(parts, ", ")
}

// ParseVoices reads the voices that FormatVoices writes. Both the speaker
// and the slot override are optional.
func ParseVoices(s string) ([]stacks.Voice, error) {
	var out []stacks.Voice
	for part := range strings.SplitSeq(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, rest, ok := strings.Cut(part, "=")
		if !ok {
			return nil, fmt.Errorf("%q: write name=model or name=model@speaker", part)
		}
		rest, count, hasSlots := strings.Cut(rest, ":")
		var slots int
		if hasSlots {
			n, err := strconv.Atoi(strings.TrimSpace(count))
			if err != nil || n < 0 || n > models.MaxParallel {
				return nil, fmt.Errorf("%q: parallel requests must be 0 to %d", part, models.MaxParallel)
			}
			slots = n
		}
		model, speaker, _ := strings.Cut(rest, "@")
		out = append(out, stacks.Voice{Name: strings.TrimSpace(name), Model: strings.TrimSpace(model),
			Speaker: strings.TrimSpace(speaker), Parallel: slots})
	}
	return out, nil
}
