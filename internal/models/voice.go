package models

import (
	"github.com/diffsec/sibyl/internal/gguf"
)

// The kinds of voice model. A speech model turns text into audio for
// /v1/audio/speech, and a transcription model turns audio into text for
// /v1/audio/transcriptions. llama.cpp loads both with a projector.
const (
	KindSpeech        = "speech"
	KindTranscription = "transcription"
)

// SpeechContext and TranscriptionContext are the contexts that a voice model
// gets when its settings name none. On the test host (llama.cpp b13082,
// 2026-12-17), Fish Audio S2 Pro took 4 GiB more at its native 32,768 tokens
// than at 4,096, and spoke the same 7 s of audio at both. Chatterbox Turbo
// warns above its trained context of 8,196 tokens.
const (
	SpeechContext        = 4096
	TranscriptionContext = 8192
)

// Voice reports a speech or a transcription model.
func (m Model) Voice() bool { return m.Kind != "" }

// VoiceContext returns the default context of a voice model of kind, or 0.
func VoiceContext(kind string) int {
	switch kind {
	case KindSpeech:
		return SpeechContext
	case KindTranscription:
		return TranscriptionContext
	default:
		return 0
	}
}

// ProjectorKind reads the kind of model that the projector at path makes of
// its model: KindSpeech for a projector with an audio generator, which every
// llama.cpp TTS model has, KindTranscription for one with an audio encoder
// and no image encoder, and "" for the rest. The architecture of the model
// file cannot tell: Chatterbox Turbo is gpt2 and Fish Audio S2 Pro is qwen3.
// A projector for audio and images, as Qwen2.5-Omni has, makes a chat model.
func ProjectorKind(path string) (string, error) {
	vals, err := gguf.ReadFile(path, func(k string) bool {
		return k == "clip.has_gen_audio_encoder" || k == "clip.has_audio_encoder" || k == "clip.has_vision_encoder"
	})
	if err != nil {
		return "", err
	}
	switch {
	case vals["clip.has_gen_audio_encoder"].Num != 0:
		return KindSpeech, nil
	case vals["clip.has_audio_encoder"].Num != 0 && vals["clip.has_vision_encoder"].Num == 0:
		return KindTranscription, nil
	default:
		return "", nil
	}
}
