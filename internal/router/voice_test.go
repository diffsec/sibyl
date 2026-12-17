package router

import "testing"

// TestPreferLoadedSkipsVoice checks that a loaded speech model never stands
// in for a chat model: it cannot answer chat requests.
func TestPreferLoadedSkipsVoice(t *testing.T) {
	c := &Config{Models: []LocalModel{{ID: "voice", Kind: "speech"}, {ID: "embed", Embedding: true}, {ID: "chat"}, {ID: "big"}}}
	if got := c.preferLoaded([]string{"voice", "embed", "chat"}, "big"); got != "chat" {
		t.Errorf("preferLoaded = %q, want chat", got)
	}
	if got := c.preferLoaded([]string{"voice"}, "big"); got != "big" {
		t.Errorf("preferLoaded with only a voice model = %q, want big", got)
	}
}
