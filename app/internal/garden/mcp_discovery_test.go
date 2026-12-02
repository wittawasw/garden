package garden

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestDiscoverMCPTools(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct {
			ID     *int
			Method string
			Params struct{ Cursor string }
		}
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("authorization header missing")
		}
		if call.Method != "initialize" && (r.Header.Get("Mcp-Session-Id") != "test-session" ||
			r.Header.Get("MCP-Protocol-Version") != "2025-06-18") {
			t.Error("negotiated session or protocol version missing")
		}
		w.Header().Set("Content-Type", "application/json")
		switch call.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "test-session")
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18"}}`)
		case "notifications/initialized":
			if call.ID != nil {
				t.Error("notification has an ID")
			}
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			if call.Params.Cursor == "" {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "id: first-event\ndata:\n\n")
				fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\"}\n\n")
				fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"tools\":[{\"name\":\"first\"}],\"nextCursor\":\"next\"}}\n\n")
			} else if call.Params.Cursor == "next" {
				fmt.Fprint(w, `{"jsonrpc":"2.0","id":3,"result":{"tools":[{"name":"second","description":"Another tool"}]}}`)
			} else {
				t.Errorf("unexpected cursor %q", call.Params.Cursor)
				w.WriteHeader(http.StatusBadRequest)
			}
		default:
			t.Errorf("unexpected method %q", call.Method)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()

	got, err := discoverMCPTools(context.Background(), server.URL, runtimeCredential{Secret: "test-token"})
	want := []mcpTool{{Name: "first"}, {Name: "second", Description: "Another tool"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v; want %+v", got, err, want)
	}
}
