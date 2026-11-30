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
	for _, step := range []struct {
		route string
		form  url.Values
	}{
		{"provider", url.Values{"name": {"Local"}, "endpoint": {provider.URL + "/v1"}}},
		{"agent", url.Values{"name": {"Assistant"}, "model": {"test"}, "provider": {"1"}}},
		{"assign", url.Values{"agent": {"1"}}},
	} {
		r := httptest.NewRequest("POST", "/assistant/"+step.route, nil)
		r.PostForm = step.form
		w := httptest.NewRecorder()
		web.assistantSettings(w, r, "csrf")
		if w.Code != 303 {
			t.Fatalf("setup %s: %d %s", step.route, w.Code, w.Body.String())
		}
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
}

func TestGardenMCPDiscovery(t *testing.T) {
	m := http.NewServeMux()
	web := Web{}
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
