package hf

import (
	"context"
	"fmt"
	"net/url"
	"slices"
)

// Adapter is one GGUF repository whose card names a model as the base of
// an adapter. Hugging Face takes the relation from the card's
// base_model_relation, which the author sets, so a repository can also
// hold a model with the adapter merged in. The System API reads
// general.type from each downloaded file to tell them apart.
type Adapter struct {
	Repo string `json:"repo"`
	// Base is the model that the card names, and Depth is how many
	// base_model steps it is above the installed repository.
	Base      string `json:"base"`
	Depth     int    `json:"depth"`
	Downloads int    `json:"downloads"`
	Likes     int    `json:"likes"`
	// Harness is true for a repository tagged harness-adapter: an adapter
	// trained inside an agent harness, such as Pi or Hermes Agent.
	Harness bool `json:"harness,omitempty"`
}

// SearchAdapters finds GGUF repositories whose card names base as the
// base model of an adapter, most downloaded first.
func (c *Client) SearchAdapters(ctx context.Context, base string, limit int) ([]Adapter, error) {
	if !ValidRepo(base) {
		return nil, fmt.Errorf("invalid repository %q", base)
	}
	q := url.Values{
		"filter": {"gguf", "base_model:adapter:" + base},
		"sort":   {"downloads"}, "limit": {fmt.Sprint(limit)},
	}
	var found []struct {
		Summary
		Tags []string `json:"tags"`
	}
	if err := c.get(ctx, c.Base+"/api/models?"+q.Encode(), &found); err != nil {
		return nil, err
	}
	out := make([]Adapter, 0, len(found))
	for _, s := range found {
		if !ValidRepo(s.ID) {
			continue
		}
		out = append(out, Adapter{Repo: s.ID, Base: base, Downloads: s.Downloads, Likes: s.Likes,
			Harness: slices.Contains(s.Tags, "harness-adapter")})
	}
	return out, nil
}
