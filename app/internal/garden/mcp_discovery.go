package garden

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

type mcpTool struct {
	Name        string
	Description string
}

func (w *Web) refreshMCP(ctx context.Context, name, endpoint string) error {
	lock, _ := w.mcpDiscovery.LoadOrStore(name, &sync.Mutex{})
	mutex := lock.(*sync.Mutex)
	mutex.Lock()
	defer mutex.Unlock()

	credential, err := w.s.credential("mcp", name)
	var tools []mcpTool
	switch {
	case err != nil && !errors.Is(err, os.ErrNotExist):
		err = errors.New("Could not read the saved credential.")
	default:
		if credential.Endpoint != endpoint {
			credential.Secret = ""
		}
		tools, err = discoverMCPTools(ctx, endpoint, credential)
	}
	if err != nil {
		_, err = w.s.db.ExecContext(ctx, "UPDATE mcp_resources SET tool_check=? WHERE name=? AND endpoint=?", err.Error(), name, endpoint)
		return err
	}
	data, err := json.Marshal(tools)
	if err != nil {
		return err
	}
	_, err = w.s.db.ExecContext(ctx, "UPDATE mcp_resources SET tools_json=?, tool_check='ok' WHERE name=? AND endpoint=?", string(data), name, endpoint)
	return err
}

func discoverMCPTools(ctx context.Context, endpoint string, credential runtimeCredential) ([]mcpTool, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	var session, version string
	id := 0
	call := func(method string, params map[string]any, result any) error {
		payload := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
		if result != nil {
			id++
			payload["id"] = id
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return errors.New("Invalid MCP endpoint.")
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if credential.Secret != "" {
			credential.authorize(req)
		}
		if session != "" {
			req.Header.Set("Mcp-Session-Id", session)
		}
		if version != "" {
			req.Header.Set("MCP-Protocol-Version", version)
		}
		resp, err := client.Do(req)
		if err != nil {
			return errors.New("Could not reach the MCP endpoint.")
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("MCP %s returned HTTP %d.", method, resp.StatusCode)
		}
		if method == "initialize" {
			session = resp.Header.Get("Mcp-Session-Id")
		}
		if result == nil {
			return nil
		}
		if err := readMCPResult(resp, id, result); err != nil {
			return fmt.Errorf("MCP %s: %w", method, err)
		}
		return nil
	}
	var initialized struct{ ProtocolVersion string }
	if err := call("initialize", map[string]any{
		"protocolVersion": "2025-11-25",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]string{"name": "Garden", "version": "1.0"},
	}, &initialized); err != nil {
		return nil, err
	}
	version = initialized.ProtocolVersion
	if version == "" {
		return nil, errors.New("MCP initialize omitted the protocol version.")
	}
	if err := call("notifications/initialized", map[string]any{}, nil); err != nil {
		return nil, err
	}
	tools := []mcpTool{}
	params := map[string]any{}
	for page := 0; page < 20; page++ {
		var listed struct {
			Tools      []mcpTool
			NextCursor string
		}
		if err := call("tools/list", params, &listed); err != nil {
			return nil, err
		}
		if listed.Tools == nil {
			return nil, errors.New("MCP tools/list omitted the tool list.")
		}
		tools = append(tools, listed.Tools...)
		if listed.NextCursor == "" {
			return tools, nil
		}
		params["cursor"] = listed.NextCursor
	}
	return nil, errors.New("MCP tools/list exceeded the page limit.")
}

func readMCPResult(resp *http.Response, id int, result any) error {
	decode := func(data []byte) (bool, error) {
		var message struct {
			ID     json.RawMessage
			Result json.RawMessage
			Error  *struct{ Code int }
		}
		if err := json.Unmarshal(data, &message); err != nil {
			return false, errors.New("invalid JSON-RPC response")
		}
		if string(message.ID) != fmt.Sprint(id) {
			return false, nil
		}
		if message.Error != nil {
			return true, fmt.Errorf("JSON-RPC error %d", message.Error.Code)
		}
		if len(message.Result) == 0 || string(message.Result) == "null" || json.Unmarshal(message.Result, result) != nil {
			return true, errors.New("invalid JSON-RPC result")
		}
		return true, nil
	}
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	body := io.LimitReader(resp.Body, 2<<20)
	if mediaType == "text/event-stream" {
		scanner := bufio.NewScanner(body)
		scanner.Buffer(make([]byte, 4096), 2<<20)
		var event strings.Builder
		for scanner.Scan() {
			line := scanner.Text()
			if data, ok := strings.CutPrefix(line, "data:"); ok {
				event.WriteString(strings.TrimPrefix(data, " "))
				event.WriteByte('\n')
			}
			if line == "" && event.Len() > 0 {
				if data := strings.TrimSpace(event.String()); data != "" {
					found, err := decode([]byte(data))
					if found || err != nil {
						return err
					}
				}
				event.Reset()
			}
		}
	} else {
		data, err := io.ReadAll(body)
		if err == nil {
			found, err := decode(data)
			if found || err != nil {
				return err
			}
		}
	}
	return errors.New("no matching JSON-RPC response")
}
