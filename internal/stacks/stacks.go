// Package stacks holds the model stacks: a chat model and its voice
// models, which run together under one name. docs/design/model-stacks.md
// describes the design.
package stacks

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"

	"go.yaml.in/yaml/v3"

	"github.com/diffsec/sibyl/internal/models"
)

// FileName is the stacks file in the configuration directory.
const FileName = "stacks.yaml"

// Member roles. A member's llama-swap entry is <stack>.<role>, and a
// speech member's is <stack>.speech.<voice>.
const (
	RoleChat          = "chat"
	RoleSpeech        = "speech"
	RoleTranscription = "transcription"
)

// Stack is one stack.
type Stack struct {
	// Chat is the ID of the chat model.
	Chat string `yaml:"chat" json:"chat"`
	// Parallel overrides the chat model's slots. Zero inherits the model setting.
	Parallel int `yaml:"parallel,omitempty" json:"parallel,omitempty"`
	// Explicit chat defaults override the stack preset, then model defaults.
	Preset   string          `yaml:"preset,omitempty" json:"preset,omitempty"`
	Sampling models.Sampling `yaml:"sampling,omitempty" json:"sampling,omitzero"`
	// MinCtx is the smallest context that the chat model must get. The
	// apply fails when the fit gives less.
	MinCtx int `yaml:"min_ctx,omitempty" json:"min_ctx,omitempty"`
	// Speech lists the speech members. The first is the default voice.
	Speech []Voice `yaml:"speech,omitempty" json:"speech,omitempty"`
	// Transcription is the ID of the transcription model, if any.
	Transcription         string `yaml:"transcription,omitempty" json:"transcription,omitempty"`
	TranscriptionParallel int    `yaml:"transcription_parallel,omitempty" json:"transcription_parallel,omitempty"`
	// VoiceCloning lets a client send its own reference clip. A speaker
	// that the owner sets on a member is not affected.
	VoiceCloning bool `yaml:"voice_cloning,omitempty" json:"voice_cloning,omitempty"`
}

// Voice is one speech member: a voice name, the speech model that speaks
// it, and the reference clip that it always speaks with, if any.
type Voice struct {
	Name     string `yaml:"name" json:"name"`
	Model    string `yaml:"model" json:"model"`
	Speaker  string `yaml:"speaker,omitempty" json:"speaker,omitempty"`
	Parallel int    `yaml:"parallel,omitempty" json:"parallel,omitempty"`
}

// File is stacks.yaml.
type File struct {
	Stacks map[string]Stack `yaml:"stacks" json:"stacks"`
}

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// ValidName checks a stack, voice or clip name.
func ValidName(name string) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("name %q: use 1 to 32 lowercase letters, digits and dashes", name)
	}
	return nil
}

// Load reads stacks.yaml. A missing file is an empty set of stacks.
func Load(path string) (File, error) {
	f := File{Stacks: map[string]Stack{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return f, err
	}
	if err := yaml.Unmarshal(b, &f); err != nil {
		return f, fmt.Errorf("parse %s: %w", path, err)
	}
	if f.Stacks == nil {
		f.Stacks = map[string]Stack{}
	}
	return f, nil
}

// Marshal renders stacks.yaml.
func Marshal(f File) ([]byte, error) { return yaml.Marshal(f) }

// Validate checks the form of a stack: its name, the names of its voices,
// and that each member is named. It does not check the models, which
// CheckModels does.
func (s Stack) Validate(name string) error {
	if err := ValidName(name); err != nil {
		return fmt.Errorf("stack: %w", err)
	}
	if name == "auto" {
		return errors.New("stack: auto is the name of the routing profile")
	}
	if s.Chat == "" {
		return fmt.Errorf("stack %s: chat is required", name)
	}
	if s.MinCtx < 0 {
		return fmt.Errorf("stack %s: min_ctx must not be negative", name)
	}
	if s.Transcription == "" && s.TranscriptionParallel != 0 {
		return fmt.Errorf("stack %s: transcription_parallel requires a transcription model", name)
	}
	if s.Preset != "" && !slices.Contains(models.Presets, s.Preset) {
		return fmt.Errorf("stack %s: unknown sampling preset %q", name, s.Preset)
	}
	if err := s.Sampling.Validate(); err != nil {
		return fmt.Errorf("stack %s: %w", name, err)
	}
	seen := map[string]bool{}
	for _, v := range s.Speech {
		if err := ValidName(v.Name); err != nil {
			return fmt.Errorf("stack %s: voice: %w", name, err)
		}
		if seen[v.Name] {
			return fmt.Errorf("stack %s: voice %s is listed twice", name, v.Name)
		}
		seen[v.Name] = true
		if v.Model == "" {
			return fmt.Errorf("stack %s: voice %s has no model", name, v.Name)
		}
		if v.Speaker != "" {
			if err := ValidName(v.Speaker); err != nil {
				return fmt.Errorf("stack %s: voice %s: speaker: %w", name, v.Name, err)
			}
		}
	}
	return nil
}

// Model is what CheckModels needs to know of an installed model.
type Model struct {
	ID string
	// Kind is "speech", "transcription", or empty for a chat model.
	Kind string
	// Part is true for a drafter or an adapter, which cannot run alone.
	Part      bool
	Embedding bool
}

// CheckModels checks that each member is an installed model of the right
// kind. A stack name must not be the ID of an installed model, because
// the router could not tell them apart.
func (s Stack) CheckModels(name string, installed []Model) error {
	byID := make(map[string]Model, len(installed))
	for _, m := range installed {
		byID[m.ID] = m
	}
	if _, ok := byID[name]; ok {
		return fmt.Errorf("stack %s: an installed model has this ID", name)
	}
	want := func(id, kind, what string) error {
		m, ok := byID[id]
		switch {
		case !ok:
			return fmt.Errorf("stack %s: %s %q is not installed", name, what, id)
		case m.Part:
			return fmt.Errorf("stack %s: %s %q is a drafter or an adapter", name, what, id)
		case m.Embedding:
			return fmt.Errorf("stack %s: %s %q is an embedding model", name, what, id)
		case m.Kind != kind:
			got := m.Kind
			if got == "" {
				got = "chat"
			}
			return fmt.Errorf("stack %s: %s %q is a %s model", name, what, id, got)
		}
		return nil
	}
	if err := want(s.Chat, "", "chat model"); err != nil {
		return err
	}
	for _, v := range s.Speech {
		if err := want(v.Model, RoleSpeech, "voice "+v.Name); err != nil {
			return err
		}
	}
	if s.Transcription != "" {
		if err := want(s.Transcription, RoleTranscription, "transcription model"); err != nil {
			return err
		}
	}
	return nil
}

// Member is one model of a stack with its llama-swap entry.
type Member struct {
	Entry string `json:"entry"`
	Model string `json:"model"`
	Role  string `json:"role"`
	// Voice is the voice name of a speech member.
	Voice   string `json:"voice,omitempty"`
	Speaker string `json:"speaker,omitempty"`
	// Parallel is the stack override, not the inherited count.
	Parallel int `json:"parallel,omitempty"`
}

// Members lists the members of a stack: the chat model, then the speech
// members in order, then the transcription model.
func (s Stack) Members(name string) []Member {
	out := []Member{{Entry: name + "." + RoleChat, Model: s.Chat, Role: RoleChat, Parallel: s.Parallel}}
	for _, v := range s.Speech {
		out = append(out, Member{Entry: name + "." + RoleSpeech + "." + v.Name, Model: v.Model, Role: RoleSpeech,
			Voice: v.Name, Speaker: v.Speaker, Parallel: v.Parallel})
	}
	if s.Transcription != "" {
		out = append(out, Member{Entry: name + "." + RoleTranscription, Model: s.Transcription, Role: RoleTranscription,
			Parallel: s.TranscriptionParallel})
	}
	return out
}

// Names returns the stack names in order.
func (f File) Names() []string {
	names := make([]string, 0, len(f.Stacks))
	for n := range f.Stacks {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// Uses returns the stacks that have model id as a member.
func (f File) Uses(id string) []string {
	var out []string
	for _, n := range f.Names() {
		if slices.ContainsFunc(f.Stacks[n].Members(n), func(m Member) bool { return m.Model == id }) {
			out = append(out, n)
		}
	}
	return out
}

// UsesSpeaker returns the stacks that speak with clip name.
func (f File) UsesSpeaker(name string) []string {
	var out []string
	for _, n := range f.Names() {
		if slices.ContainsFunc(f.Stacks[n].Speech, func(v Voice) bool { return v.Speaker == name }) {
			out = append(out, n)
		}
	}
	return out
}
