package garden

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestAssistantStreamsProjectLookupAndDraft(t *testing.T) {
	store, _ := testStore(t)
	turns := 0
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		var payload struct {
			Messages []struct{ Role, Content string }
		}
		if e := json.NewDecoder(r.Body).Decode(&payload); e != nil {
			t.Error(e)
		}
		if len(payload.Messages) == 0 || payload.Messages[0].Content != "Test assistant prompt" {
			t.Error("missing configured system prompt")
		}
		name, args := "list_projects", "{}"
		if turns == 1 {
			last := payload.Messages[len(payload.Messages)-1]
			if last.Role != "tool" || !strings.Contains(last.Content, "Project A") {
				t.Error("missing project lookup result")
			}
			name, args = "create_draft", `{"project_id":1,"title":"Undo note deletion","goal":"Restore a deleted note."}`
		}
		turns++
		for _, delta := range []object{{"tool_calls": []object{{"index": 0, "id": "call", "function": object{"name": name, "arguments": args[:1]}}}}, {"tool_calls": []object{{"index": 0, "function": object{"arguments": args[1:]}}}}} {
			b, _ := json.Marshal(object{"choices": []object{{"delta": delta}}})
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
	}))
	defer provider.Close()
	web := Web{s: store}
	disableMCP := func(want int) {
		req := httptest.NewRequest("POST", "/settings/mcp/internal", nil)
		req.PostForm = url.Values{"action": {"disable"}}
		out := httptest.NewRecorder()
		web.settingsPage(out, req, "csrf")
		if out.Code != want {
			t.Fatalf("disable MCP: %d, want %d", out.Code, want)
		}
	}
	disableMCP(303)
	for _, step := range []struct {
		route string
		form  url.Values
	}{
		{"/assistant/provider", url.Values{"name": {"Local"}, "endpoint": {provider.URL + "/v1"}}},
		{"/settings/assistant", url.Values{"enabled": {"on"}, "model": {"test"}, "provider": {"1"}, "prompt": {"Test assistant prompt"}}},
	} {
		r := httptest.NewRequest("POST", step.route, nil)
		r.PostForm = step.form
		w := httptest.NewRecorder()
		web.assistantSettings(w, r, "csrf")
		if w.Code != 303 {
			t.Fatalf("setup %s: %d %s", step.route, w.Code, w.Body.String())
		}
	}
	disableMCP(409)
	var enabled bool
	if err := store.db.QueryRow("SELECT enabled FROM mcp_resources WHERE name='internal'").Scan(&enabled); err != nil || !enabled {
		t.Fatalf("expected enabled MCP after assignment: %v", err)
	}
	if _, err := store.db.Exec("INSERT INTO projects(name,path) VALUES('Project A','/project-a')"); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/assistant/chat", nil)
	r.PostForm = url.Values{"message": {"Draft an intent to undo deleting a note in Project A."}}
	w := httptest.NewRecorder()
	web.assistantChat(w, r, "csrf")
	if turns != 2 || !strings.Contains(w.Body.String(), "/intents/1") {
		t.Fatalf("draft response: %s", w.Body.String())
	}
	i, e := store.intent(1)
	if e != nil || i.Status != "draft" || i.Agent != "" || i.Check != "" {
		t.Fatalf("unexpected draft: %+v %v", i, e)
	}
	r.SetPathValue("id", "1")
	w = httptest.NewRecorder()
	web.detail(w, r, "csrf")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Execution agent") {
		t.Fatalf("draft page: %d", w.Code)
	}
	req := httptest.NewRequest("POST", "/assistant/disable", nil)
	out := httptest.NewRecorder()
	web.assistantSettings(out, req, "csrf")
	if out.Code != 303 {
		t.Fatal(out.Body.String())
	}
	disableMCP(303)
	mux := http.NewServeMux()
	web.RegisterMCP(mux, "test")
	req = httptest.NewRequest("POST", "http://localhost/mcp", nil)
	req.Header.Set("Authorization", "Bearer test")
	out = httptest.NewRecorder()
	mux.ServeHTTP(out, req)
	if out.Code != 503 {
		t.Fatalf("disabled MCP returned %d", out.Code)
	}
}

func TestGardenMCPDiscovery(t *testing.T) {
	m := http.NewServeMux()
	store, _ := testStore(t)
	web := Web{s: store}
	web.RegisterMCP(m, "test-token")
	for _, method := range []string{"initialize", "tools/list", "ping"} {
		req := httptest.NewRequest("POST", "http://localhost:8080/mcp", strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q}`, method)))
		req.Header.Set("Authorization", "Bearer test-token")
		w := httptest.NewRecorder()
		m.ServeHTTP(w, req)
		var response struct{ Result json.RawMessage }
		if json.Unmarshal(w.Body.Bytes(), &response) != nil || response.Result == nil {
			t.Fatalf("%s: %s", method, w.Body.String())
		}
		if method == "tools/list" && !strings.Contains(string(response.Result), "create_draft") {
			t.Fatal("draft tool missing")
		}
	}
	req := httptest.NewRequest("POST", "http://localhost:8080/mcp", nil)
	w := httptest.NewRecorder()
	m.ServeHTTP(w, req)
	if w.Code != 401 {
		t.Fatalf("unauthenticated status %d", w.Code)
	}
}
