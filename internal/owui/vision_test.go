package owui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestSyncModelVisionPreservesWorkspaceChoices(t *testing.T) {
	original := `{"id":"local","name":"My model","base_model_id":null,"is_active":false,"params":{"system":"Keep my instructions","temperature":0.3},"access_control":{"read":{"user_ids":["u1"]}},"access_grants":[{"principal_id":"u1","permission":"read"}],"meta":{"description":"Owner description","tags":[{"name":"private"}],"capabilities":{"vision":false,"citations":false,"web_search":true}},"updated_at":9007199254740993}`
	var saved map[string]json.RawMessage
	if err := json.Unmarshal([]byte(original), &saved); err != nil {
		t.Fatal(err)
	}
	updates := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer admin" {
			t.Error("admin authentication missing")
		}
		switch r.URL.Path {
		case "/api/v1/models/model":
			if r.URL.Query().Get("id") != "local" {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(saved)
		case "/api/v1/models/model/update":
			if r.URL.Query().Get("id") != "local" {
				t.Error("wrong workspace model updated")
			}
			updates++
			_ = json.NewDecoder(r.Body).Decode(&saved)
			_, _ = w.Write([]byte(`{}`))
		default:
			t.Errorf("unexpected request: %s %s; sync must not create models", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := New(srv.URL, "admin")
	ctx := context.Background()
	for i, enabled := range []bool{true, true, false} {
		changed, err := c.SyncModelVision(ctx, map[string]bool{"local": enabled, "unsaved": true})
		if err != nil {
			t.Fatal(err)
		}
		if changed != (i != 1) {
			t.Errorf("sync %d changed=%v, want %v", i, changed, i != 1)
		}
	}
	if updates != 2 {
		t.Errorf("sync made %d updates, want enable and disable only", updates)
	}
	var before map[string]json.RawMessage
	_ = json.Unmarshal([]byte(original), &before)
	for key, want := range before {
		if key == "meta" {
			continue
		}
		var compactWant, compactGot any
		_ = json.Unmarshal(want, &compactWant)
		_ = json.Unmarshal(saved[key], &compactGot)
		if !reflect.DeepEqual(compactGot, compactWant) || key == "updated_at" && string(saved[key]) != string(want) {
			t.Errorf("workspace field %s changed: %s, want %s", key, saved[key], want)
		}
	}
	var meta struct {
		Description  string              `json:"description"`
		Tags         []map[string]string `json:"tags"`
		Capabilities map[string]bool     `json:"capabilities"`
	}
	_ = json.Unmarshal(saved["meta"], &meta)
	if meta.Description != "Owner description" || meta.Tags[0]["name"] != "private" || meta.Capabilities["vision"] || meta.Capabilities["citations"] || !meta.Capabilities["web_search"] {
		t.Errorf("unrelated metadata changed: %+v", meta)
	}
}
