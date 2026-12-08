package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"net/http"
	"testing"
)

func TestWebSearchGoesToAnthropic(t *testing.T) {
	r := newRig(t, nil, nil)
	body := []byte(`{"model":"cubbit/mimir-pro","max_tokens":32000,"stream":true,
	 "tools":[{"type":"web_search_20250305","name":"web_search","max_uses":8}],
	 "messages":[{"role":"user","content":"Perform a web search for the query: go 1.30 release"}]}`)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write(body)
	_ = zw.Close()

	for _, c := range []struct {
		name, enc string
		body      []byte
	}{{"plain", "", body}, {"gzip", "gzip", gz.Bytes()}} {
		t.Run(c.name, func(t *testing.T) {
			req, _ := http.NewRequest("POST", r.srv.URL+"/v1/messages?beta=true", bytes.NewReader(c.body))
			for k, v := range claudeHeaders {
				req.Header.Set(k, v)
			}
			if c.enc != "" {
				req.Header.Set("Content-Encoding", c.enc)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Fatalf("status %d", resp.StatusCode)
			}
			got := r.anth.last(t)
			var sent map[string]any
			if err := json.Unmarshal(got.body, &sent); err != nil {
				t.Fatalf("anthropic got an unreadable body (Content-Encoding %q): %v", got.header.Get("Content-Encoding"), err)
			}
			if e := got.header.Get("Content-Encoding"); e != "" {
				t.Fatalf("anthropic got a plain body labelled Content-Encoding %q", e)
			}
			if sent["model"] != webSearchModel || got.header.Get("Authorization") != claudeHeaders["Authorization"] {
				t.Fatalf("anthropic got model %v, auth %q", sent["model"], got.header.Get("Authorization"))
			}
			if tools := sent["tools"].([]any); tools[0].(map[string]any)["type"] != "web_search_20250305" {
				t.Fatalf("tools changed: %v", tools)
			}
		})
	}
	if r.mimir.count() != 0 {
		t.Fatalf("mimir saw %d requests", r.mimir.count())
	}
	for _, l := range r.logs(t) {
		if l["route"] != "anthropic" || l["model"] != webSearchModel || l["web_search_for"] != "cubbit/mimir-pro" {
			t.Fatalf("log line %v", l)
		}
	}

	r.post(t, "/v1/messages", convo(false))
	if r.mimir.count() != 1 {
		t.Fatal("a request with only client tools left Mimir")
	}
}
