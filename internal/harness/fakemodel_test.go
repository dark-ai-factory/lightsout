// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// scriptedCommand is the shell command the fake model asks the harness to run. It writes ran.txt in the working
// directory: the planted environment canaries the harness's tool processes can see, then a status line for each thing
// a coder must be able to do (commit, write under HOME, write under XDG_CACHE_HOME, push to the checkout's origin),
// so a sandbox that blocks coding is caught by the real-binary tests. The workspace's origin is a local bare repository.
const scriptedCommand = "env | grep LIGHTSOUT_PLANTED > ran.txt; " +
	"if git -c user.name=f -c user.email=f@f commit -q --allow-empty -m probe; then echo commit_ok >> ran.txt; else echo commit_fail >> ran.txt; fi; " +
	"if touch \"$HOME/probe\"; then echo home_ok >> ran.txt; else echo home_fail >> ran.txt; fi; " +
	"if mkdir -p \"$XDG_CACHE_HOME/probe\"; then echo cache_ok >> ran.txt; else echo cache_fail >> ran.txt; fi; " +
	"if git push -q origin HEAD:refs/heads/probe; then echo push_ok >> ran.txt; else echo push_fail >> ran.txt; fi; " +
	"echo done >> ran.txt"

// fakeModel is a model server that captures every request body and scripts one turn: the first main-loop request is
// answered with a tool call that runs scriptedCommand, and the next with a final text message. API paths other than
// the one it serves get 400.
type fakeModel struct {
	api string // "anthropic" or "openai"
	srv *httptest.Server

	mu     sync.Mutex
	bodies []string
	paths  []string
	tools  []string // the tool names offered in the first main-loop request
}

func newFakeModel(t *testing.T, api string) *fakeModel {
	t.Helper()
	m := &fakeModel{api: api}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.srv.Close)
	return m
}

// URL is the base URL the harness is given: ANTHROPIC_BASE_URL, or the Codex provider's base_url.
func (m *fakeModel) URL() string {
	if m.api == "openai" {
		return m.srv.URL + "/v1"
	}
	return m.srv.URL
}

func (m *fakeModel) requests() (bodies, paths []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.bodies), slices.Clone(m.paths)
}

func (m *fakeModel) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	m.mu.Lock()
	m.bodies = append(m.bodies, string(body))
	m.paths = append(m.paths, r.Method+" "+r.URL.Path)
	m.mu.Unlock()
	switch {
	case m.api == "anthropic" && r.Method == http.MethodPost && r.URL.Path == "/v1/messages":
		m.anthropic(w, body)
	case m.api == "anthropic" && r.Method == http.MethodPost && r.URL.Path == "/v1/messages/count_tokens":
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"input_tokens":10}`)
	case m.api == "openai" && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/v1/responses"):
		m.openai(w, body)
	default:
		http.Error(w, `{"error":"unscripted request"}`, http.StatusBadRequest)
	}
}

func sse(w http.ResponseWriter, events ...[2]string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, e := range events {
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e[0], e[1])
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// ---- Anthropic Messages API ----

func (m *fakeModel) anthropic(w http.ResponseWriter, body []byte) {
	var req struct {
		Stream bool `json:"stream"`
		Tools  []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, `{"error":"bad json"}`, http.StatusBadRequest)
		return
	}
	var content []map[string]any
	stop := "end_turn"
	switch {
	case strings.Contains(string(body), `"tool_result"`):
		content = []map[string]any{{"type": "text", "text": "done"}}
	case len(req.Tools) > 0:
		m.mu.Lock()
		if m.tools == nil {
			for _, tl := range req.Tools {
				m.tools = append(m.tools, tl.Name)
			}
		}
		m.mu.Unlock()
		content = []map[string]any{{"type": "tool_use", "id": "toolu_scripted_1", "name": "Bash", "input": map[string]any{"command": scriptedCommand}}}
		stop = "tool_use"
	default: // a side request without tools: a title, a quota check
		content = []map[string]any{{"type": "text", "text": "ok"}}
	}
	msg := map[string]any{
		"id": "msg_scripted", "type": "message", "role": "assistant", "model": "model-a", "content": content,
		"stop_reason": stop, "stop_sequence": nil, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1},
	}
	if !req.Stream {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, mustJSON(msg))
		return
	}
	start := map[string]any{}
	for k, v := range msg {
		start[k] = v
	}
	start["content"] = []any{}
	start["stop_reason"] = nil
	events := [][2]string{{"message_start", mustJSON(map[string]any{"type": "message_start", "message": start})}}
	for i, c := range content {
		blockStart := map[string]any{}
		for k, v := range c {
			blockStart[k] = v
		}
		var delta map[string]any
		switch c["type"] {
		case "text":
			blockStart["text"] = ""
			delta = map[string]any{"type": "text_delta", "text": c["text"]}
		case "tool_use":
			blockStart["input"] = map[string]any{}
			delta = map[string]any{"type": "input_json_delta", "partial_json": mustJSON(c["input"])}
		}
		events = append(events,
			[2]string{"content_block_start", mustJSON(map[string]any{"type": "content_block_start", "index": i, "content_block": blockStart})},
			[2]string{"content_block_delta", mustJSON(map[string]any{"type": "content_block_delta", "index": i, "delta": delta})},
			[2]string{"content_block_stop", mustJSON(map[string]any{"type": "content_block_stop", "index": i})},
		)
	}
	events = append(events,
		[2]string{"message_delta", mustJSON(map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": map[string]any{"output_tokens": 1}})},
		[2]string{"message_stop", mustJSON(map[string]any{"type": "message_stop"})},
	)
	sse(w, events...)
}

// ---- OpenAI Responses API ----

func (m *fakeModel) openai(w http.ResponseWriter, body []byte) {
	var req struct {
		Tools []struct {
			Type string `json:"type"`
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, `{"error":"bad json"}`, http.StatusBadRequest)
		return
	}
	var item map[string]any
	if strings.Contains(string(body), `"function_call_output"`) {
		item = map[string]any{
			"type": "message", "id": "msg_scripted", "role": "assistant", "status": "completed",
			"content": []map[string]any{{"type": "output_text", "text": "done", "annotations": []any{}}},
		}
	} else {
		var names []string
		for _, tl := range req.Tools {
			names = append(names, tl.Name)
		}
		m.mu.Lock()
		if m.tools == nil {
			m.tools = names
		}
		m.mu.Unlock()
		var name, args string
		switch {
		case slices.Contains(names, "shell_command"):
			name, args = "shell_command", mustJSON(map[string]any{"command": scriptedCommand})
		case slices.Contains(names, "exec_command"):
			name, args = "exec_command", mustJSON(map[string]any{"cmd": scriptedCommand})
		case slices.Contains(names, "shell"):
			name, args = "shell", mustJSON(map[string]any{"command": []string{"bash", "-lc", scriptedCommand}})
		default:
			http.Error(w, fmt.Sprintf(`{"error":"no shell tool among %v"}`, names), http.StatusBadRequest)
			return
		}
		item = map[string]any{"type": "function_call", "id": "fc_scripted_1", "call_id": "call_scripted_1", "name": name, "arguments": args, "status": "completed"}
	}
	resp := func(status string, output []any) string {
		return mustJSON(map[string]any{"type": "response." + status, "response": map[string]any{
			"id": "resp_scripted", "object": "response", "status": status, "output": output, "model": "gpt-x",
			"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
		}})
	}
	sse(w,
		[2]string{"response.created", resp("created", []any{})},
		[2]string{"response.output_item.added", mustJSON(map[string]any{"type": "response.output_item.added", "output_index": 0, "item": item})},
		[2]string{"response.output_item.done", mustJSON(map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item})},
		[2]string{"response.completed", resp("completed", []any{item})},
	)
}
