package garden

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type assistantOption struct {
	ID   int64
	Name string
}

func (w *Web) registerAssistant(m *http.ServeMux) {
	for _, route := range []string{"GET /settings/assistant", "POST /settings/assistant"} {
		m.HandleFunc(route, w.auth(w.assistantSettings))
	}
	m.HandleFunc("GET /assistant", w.auth(w.assistantSettings))
	for _, route := range []string{"provider", "agent", "assign", "disable"} {
		m.HandleFunc("POST /assistant/"+route, w.auth(w.assistantSettings))
	}
	m.HandleFunc("POST /assistant/chat", w.auth(w.assistantChat))
}
func (s *Store) assistantOptions(query string) ([]assistantOption, error) {
	rows, e := s.db.Query(query)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var options []assistantOption
	for rows.Next() {
		var o assistantOption
		if e = rows.Scan(&o.ID, &o.Name); e != nil {
			return nil, e
		}
		options = append(options, o)
	}
	return options, rows.Err()
}
func (w *Web) assistantSettings(rw http.ResponseWriter, r *http.Request, csrf string) {
	f := r.PostForm
	name := strings.TrimSpace(f.Get("name"))
	var err error
	switch r.URL.Path {
	case "/assistant/provider":
		w.saveProvider(rw, r, csrf)
		return
	case "/assistant/agent":
		model := strings.TrimSpace(f.Get("model"))
		providerID := idValue(f.Get("provider"))
		if name != "" && model != "" && providerID != 0 {
			_, err = w.s.db.Exec("INSERT INTO provider_agents(name,model,instructions,ai_provider_id) VALUES(?,?,?,?)", name, model, f.Get("instructions"), providerID)
			if err == nil {
				http.Redirect(rw, r, providerURL(providerID), http.StatusSeeOther)
				return
			}
		}
		w.providerAgentPage(rw, r, csrf)
		return
	case "/settings/assistant", "/assistant/assign":
		if r.Method == "POST" {
			provider := idValue(f.Get("provider"))
			model := strings.TrimSpace(f.Get("model"))
			prompt := f.Get("prompt")
			enabled := f.Get("enabled") == "on"
			if r.URL.Path == "/assistant/assign" {
				enabled = true
				err = w.s.db.QueryRow("SELECT ai_provider_id,model,instructions FROM provider_agents WHERE id=?", idValue(f.Get("agent"))).Scan(&provider, &model, &prompt)
				if err != nil {
					http.Error(rw, "Unknown agent.", 400)
					return
				}
				prompt = strings.TrimSpace(assistantInstructions + "\n" + prompt)
			}
			if enabled && (provider == 0 || model == "") {
				http.Error(rw, "Select a provider and enter a model to enable the assistant.", 400)
				return
			}
			var tx *sql.Tx
			tx, err = w.s.db.Begin()
			if err == nil {
				defer tx.Rollback()
				if enabled {
					_, err = tx.Exec("UPDATE mcp_resources SET enabled=1 WHERE name='internal'")
				}
				if err == nil {
					_, err = tx.Exec(`INSERT INTO assistant_settings(id,enabled,ai_provider_id,model,system_prompt) VALUES(1,?,NULLIF(?,0),?,?) ON CONFLICT(id) DO UPDATE SET enabled=excluded.enabled,ai_provider_id=excluded.ai_provider_id,model=excluded.model,system_prompt=excluded.system_prompt,provider_agent_id=NULL`, enabled, provider, model, prompt)
				}
				if err == nil {
					err = tx.Commit()
				}
			}
		}
	case "/assistant/disable":
		_, err = w.s.db.Exec("UPDATE assistant_settings SET enabled=0 WHERE id=1")
	}
	page, dest := "assistant-settings", "/settings/assistant"
	switch r.URL.Path {
	case "/assistant":
		page = "assistant"
	}
	if r.Method == "POST" && err == nil {
		http.Redirect(rw, r, dest, 303)
		return
	}
	d, e := w.page(page, csrf)
	if e == nil {
		d.Providers, e = w.s.assistantOptions("SELECT id,name FROM ai_providers ORDER BY name")
	}
	d.AssistantPrompt = assistantInstructions
	if e == nil {
		var legacy bool
		e = w.s.db.QueryRow("SELECT enabled,COALESCE(ai_provider_id,0),model,system_prompt,provider_agent_id IS NOT NULL FROM assistant_settings WHERE id=1").Scan(&d.AssistantEnabled, &d.ProviderID, &d.AssistantModel, &d.AssistantPrompt, &legacy)
		if legacy {
			d.AssistantPrompt = strings.TrimSpace(assistantInstructions + "\n" + d.AssistantPrompt)
		}
	}
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		w.fail(rw, e)
		return
	}
	if err != nil {
		d.Error = "Could not save settings. Check the selection and use a unique name."
		w.render(rw, 400, d)
		return
	}
	w.render(rw, 200, d)
}

const assistantInstructions = "You are Garden Assistant. Use list_projects to resolve registered projects before calling create_draft. Ask for clarification when the match or outcome is unclear. Only create a draft when requested. Drafts are saved for owner review. Never claim execution or invent links. The interface displays the saved draft link."

type object = map[string]any
type gardenTool struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Schema      object `json:"inputSchema"`
}

var gardenTools = []gardenTool{
	{"list_projects", "List registered project IDs and names", object{"type": "object", "properties": object{}}},
	{"create_draft", "Save a draft intent for a registered project", object{"type": "object", "properties": object{"project_id": object{"type": "integer"}, "title": object{"type": "string"}, "goal": object{"type": "string"}}, "required": []string{"project_id", "title", "goal"}}},
}

func (s *Store) callGardenTool(ctx context.Context, name, args string) (any, error) {
	switch name {
	case "list_projects":
		return s.assistantOptions("SELECT id,name FROM projects ORDER BY name,id")
	case "create_draft":
		var a struct {
			Project     int64 `json:"project_id"`
			Title, Goal string
		}
		if json.Unmarshal([]byte(args), &a) != nil {
			return nil, errors.New("Invalid tool arguments")
		}
		a.Title = strings.TrimSpace(a.Title)
		a.Goal = strings.TrimSpace(a.Goal)
		if a.Title == "" || len(a.Title) > 150 || a.Goal == "" || len(a.Goal) > 20000 {
			return nil, errors.New("Invalid draft title or outcome")
		}
		res, e := s.db.ExecContext(ctx, "INSERT INTO intents(project_id,title,goal,agent,check_cmd,budget,status) SELECT id,?,?,'','',4,'draft' FROM projects WHERE id=?", a.Title, a.Goal, a.Project)
		if e != nil {
			return nil, e
		}
		n, e := res.RowsAffected()
		if e != nil || n != 1 {
			return nil, errors.New("Unknown project")
		}
		id, e := res.LastInsertId()
		return object{"title": a.Title, "url": fmt.Sprintf("/intents/%d", id)}, e
	}
	return nil, errors.New("Unknown Garden tool")
}

type toolFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}
type streamCall struct {
	ID       string       `json:"id"`
	Function toolFunction `json:"function"`
	Index    int          `json:"index"`
}

func streamTurn(ctx context.Context, endpoint, key string, payload object, emit func(string)) (streamCall, string, error) {
	var call streamCall
	var content strings.Builder
	data, e := json.Marshal(payload)
	if e != nil {
		return call, "", e
	}
	req, e := http.NewRequestWithContext(ctx, "POST", endpoint+"/chat/completions", bytes.NewReader(data))
	if e != nil {
		return call, "", e
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, e := client.Do(req)
	if e != nil {
		return call, "", errors.New("Could not reach the AI provider")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return call, "", fmt.Errorf("AI provider returned HTTP %d", resp.StatusCode)
	}
	scan := bufio.NewScanner(io.LimitReader(resp.Body, 4<<20))
	scan.Buffer(make([]byte, 4096), 1<<20)
	for scan.Scan() {
		line, ok := strings.CutPrefix(scan.Text(), "data:")
		if !ok {
			continue
		}
		line = strings.TrimSpace(line)
		if line == "[DONE]" {
			break
		}
		var event struct {
			Choices []struct {
				Finish string `json:"finish_reason"`
				Delta  struct {
					Content string
					Calls   []streamCall `json:"tool_calls"`
				}
			}
		}
		if json.Unmarshal([]byte(line), &event) != nil {
			return call, "", errors.New("Invalid provider stream")
		}
		if len(event.Choices) == 0 {
			continue
		}
		c := event.Choices[0]
		if c.Delta.Content != "" {
			emit(c.Delta.Content)
			content.WriteString(c.Delta.Content)
		}
		for _, part := range c.Delta.Calls {
			if part.Index != 0 {
				return call, "", errors.New("Only one tool call per turn is supported")
			}
			call.ID += part.ID
			call.Function.Name += part.Function.Name
			call.Function.Arguments += part.Function.Arguments
		}
		if c.Finish == "stop" || c.Finish == "tool_calls" {
			return call, content.String(), nil
		}
	}
	return call, "", errors.New("Provider stream ended before completion")
}
func (w *Web) assistantChat(rw http.ResponseWriter, r *http.Request, _ string) {
	tx, err := w.s.db.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		w.fail(rw, err)
		return
	}
	defer tx.Rollback()

	var endpoint, file, model, instructions string
	err = tx.QueryRow("SELECT p.endpoint,p.key_file,s.model,CASE WHEN s.provider_agent_id IS NULL THEN s.system_prompt ELSE ? || char(10) || s.system_prompt END FROM assistant_settings s JOIN ai_providers p ON p.id=s.ai_provider_id WHERE s.id=1 AND s.enabled=1", assistantInstructions).Scan(&endpoint, &file, &model, &instructions)
	if err != nil {
		http.Error(rw, "Enable the assistant in Settings first.", 400)
		return
	}
	message := strings.TrimSpace(r.PostForm.Get("message"))
	if message == "" || len(message) > 12000 {
		http.Error(rw, "Enter a request of up to 12000 bytes.", 400)
		return
	}
	var key []byte
	if file != "" {
		key, err = os.ReadFile(filepath.Clean(file))
		if err != nil {
			http.Error(rw, "Provider key unavailable.", 500)
			return
		}
	}
	if err = tx.Commit(); err != nil {
		w.fail(rw, err)
		return
	}
	messages := []object{{"role": "system", "content": instructions}}
	var history []struct{ Role, Content string }
	raw := r.PostForm.Get("history")
	if len(raw) > 64000 || (raw != "" && json.Unmarshal([]byte(raw), &history) != nil) {
		http.Error(rw, "Invalid conversation history.", 400)
		return
	}
	for _, h := range history {
		if h.Role == "user" || h.Role == "assistant" {
			messages = append(messages, object{"role": h.Role, "content": h.Content})
		}
	}
	messages = append(messages, object{"role": "user", "content": message})
	defs := []object{}
	for _, t := range gardenTools {
		defs = append(defs, object{"type": "function", "function": object{"name": t.Name, "description": t.Description, "parameters": t.Schema}})
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	rc := http.NewResponseController(rw)
	_ = rc.SetWriteDeadline(time.Now().Add(95 * time.Second))
	rw.Header().Set("Content-Type", "application/x-ndjson")
	send := func(event object) {
		if json.NewEncoder(rw).Encode(event) != nil || rc.Flush() != nil {
			cancel()
		}
	}
	for turn := 0; turn < 5; turn++ {
		call, content, e := streamTurn(ctx, endpoint, string(key), object{"model": model, "messages": messages, "tools": defs, "stream": true, "parallel_tool_calls": false}, func(s string) { send(object{"text": s}) })
		if e != nil {
			send(object{"error": e.Error()})
			return
		}
		if call.Function.Name == "" {
			return
		}
		result, e := w.s.callGardenTool(ctx, call.Function.Name, call.Function.Arguments)
		if e != nil {
			send(object{"error": e.Error()})
			return
		}
		if call.Function.Name == "create_draft" {
			send(object{"draft": result})
			return
		}
		body, _ := json.Marshal(result)
		messages = append(messages, object{"role": "assistant", "content": content, "tool_calls": []object{{"id": call.ID, "type": "function", "function": call.Function}}}, object{"role": "tool", "tool_call_id": call.ID, "content": string(body)})
	}
	send(object{"error": "Assistant tool limit reached."})
}
