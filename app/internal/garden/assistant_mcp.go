package garden

import (
	"crypto/subtle"
	"encoding/json"
	"net"
	"net/http"
	"strings"
)

// RegisterMCP exposes the same draft tools used by the assistant to local MCP clients.
func (w *Web) RegisterMCP(m *http.ServeMux, token string) {
	if token == "" {
		return
	}
	m.HandleFunc("POST /mcp", func(rw http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		if !(net.ParseIP(host).IsLoopback() || host == "localhost") || !sameOrigin(r) {
			http.Error(rw, "Invalid origin", 403)
			return
		}
		auth, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(auth), []byte(token)) != 1 {
			http.Error(rw, "Unauthorized", 401)
			return
		}
		var enabled bool
		if err := w.s.db.QueryRowContext(r.Context(), "SELECT enabled FROM mcp_resources WHERE name='internal'").Scan(&enabled); err != nil {
			w.fail(rw, err)
			return
		}
		if !enabled {
			http.Error(rw, "Internal MCP is disabled.", 503)
			return
		}
		var req struct {
			Version string `json:"jsonrpc"`
			ID      json.RawMessage
			Method  string
			Params  struct {
				Name            string
				Arguments       json.RawMessage
				ProtocolVersion string
			}
		}
		rw.Header().Set("Content-Type", "application/json")
		reply := object{"jsonrpc": "2.0", "id": nil}
		if json.NewDecoder(http.MaxBytesReader(rw, r.Body, 1<<18)).Decode(&req) != nil || req.Version != "2.0" {
			reply["error"] = object{"code": -32600, "message": "Invalid JSON-RPC request"}
			rw.WriteHeader(400)
			json.NewEncoder(rw).Encode(reply)
			return
		}
		if req.ID == nil {
			rw.WriteHeader(202)
			return
		}
		reply["id"] = req.ID
		switch req.Method {
		case "initialize":
			reply["result"] = object{"protocolVersion": "2025-11-25", "serverInfo": object{"name": "garden", "version": "1"}, "capabilities": object{"tools": object{}}, "instructions": assistantInstructions}
		case "ping":
			reply["result"] = object{}
		case "tools/list":
			reply["result"] = object{"tools": gardenTools}
		case "tools/call":
			v, e := w.s.callGardenTool(r.Context(), req.Params.Name, string(req.Params.Arguments))
			text, _ := json.Marshal(v)
			if e != nil {
				text = []byte(e.Error())
			}
			reply["result"] = object{"isError": e != nil, "content": []object{{"type": "text", "text": string(text)}}}
		default:
			reply["error"] = object{"code": -32601, "message": "Unknown method"}
		}
		json.NewEncoder(rw).Encode(reply)
	})
}
