package garden

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

func intentTools() []gardenTool {
	integer := object{"type": "integer"}
	str := object{"type": "string"}
	schema := func(props object, required ...string) object {
		out := object{"type": "object", "properties": props, "additionalProperties": false}
		if len(required) > 0 {
			out["required"] = required
		}
		return out
	}
	return []gardenTool{
		{"search_intents", "Search titles, outcomes, checkpoints and reasons. Combine keywords, exact status and project ID. Returns 25 results per page, newest first.", schema(object{"keywords": str, "status": str, "project_id": integer, "offset": integer})},
		{"get_intent", "Read the complete intent, execution agent snapshot, attempt history, diffs and latest log output.", schema(object{"intent_id": integer}, "intent_id")},
		{"list_execution_agents", "List active execution agent IDs and names for assigning drafts.", schema(object{})},
		{"modify_intent", "Update supplied fields of a draft, paused or blocked intent. Agent assignment is editable only on drafts.", schema(object{"intent_id": integer, "title": str, "goal": str, "acceptance_command": str, "agent_id": integer, "budget": integer, "checkpoint": str}, "intent_id")},
		{"queue_intent", "Queue a draft or resume a paused or blocked intent using its saved settings. Use modify_intent to supply missing settings.", schema(object{"intent_id": integer}, "intent_id")},
	}
}

func (w *Web) intentTool(ctx context.Context, name, args string) (any, error) {
	if name == "list_execution_agents" {
		return w.s.assistantOptions("SELECT id,name FROM ai_agents WHERE archived=0 ORDER BY name,id")
	}
	if name == "search_intents" {
		return w.s.searchIntents(ctx, args)
	}
	var changes struct {
		ID                      int64 `json:"intent_id"`
		Title, Goal, Checkpoint *string
		Check                   *string `json:"acceptance_command"`
		Agent                   *int64  `json:"agent_id"`
		Budget                  *int
	}
	decoder := json.NewDecoder(strings.NewReader(args))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&changes); err != nil || changes.ID < 1 {
		return nil, errors.New("Provide a valid intent ID and supported fields.")
	}
	if name != "modify_intent" && (changes.Title != nil || changes.Goal != nil || changes.Checkpoint != nil || changes.Agent != nil || changes.Check != nil || changes.Budget != nil) {
		return nil, errors.New("This tool accepts only intent_id.")
	}
	i, err := w.s.intent(changes.ID)
	if err != nil {
		return nil, err
	}
	url := fmt.Sprintf("/intents/%d", i.ID)
	switch name {
	case "get_intent":
		attempts, err := w.s.attempts(i.ID)
		if err != nil {
			return nil, err
		}
		out := object{"intent": i, "attempts": attempts, "url": url}
		if i.Image != "" {
			out["attachment_url"] = url + "/image"
		}
		if len(attempts) > 0 {
			tail, err := readTail(w.s.logPath(attempts[0].ID), 48<<10)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			out["latest_output"] = tail
		}
		return out, nil
	case "queue_intent":
		if err := w.queueIntent(ctx, i, 0, ""); err != nil {
			return nil, err
		}
		return object{"id": i.ID, "status": "queued", "url": url}, nil
	}
	if i.Status != "draft" && i.Status != "paused" && i.Status != "blocked" {
		return nil, fmt.Errorf("Cannot modify a %s intent.", i.Status)
	}
	var fields []string
	var values []any
	set := func(field string, value any) { fields = append(fields, field+"=?"); values = append(values, value) }
	for _, field := range []struct {
		name  string
		value *string
		max   int
		empty bool
	}{
		{"title", changes.Title, 150, false}, {"goal", changes.Goal, 20000, false}, {"check_cmd", changes.Check, 3000, false}, {"checkpoint", changes.Checkpoint, 12000, true},
	} {
		if field.value == nil {
			continue
		}
		value := strings.TrimSpace(*field.value)
		if len(value) > field.max || (!field.empty && value == "") {
			return nil, fmt.Errorf("Invalid %s.", field.name)
		}
		set(field.name, value)
	}
	if changes.Budget != nil {
		if *changes.Budget < 1 || *changes.Budget > 12 {
			return nil, errors.New("Attempt limit must be between 1 and 12.")
		}
		set("budget", *changes.Budget)
	}
	if changes.Agent != nil {
		if i.Status != "draft" {
			return nil, errors.New("Only drafts can change execution agent.")
		}
		p, err := w.s.profile(*changes.Agent)
		if err != nil || p.Archived {
			return nil, errors.New("Choose an active execution agent.")
		}
		set("agent", p.Runtime)
		set("agent_profile", profileSnapshot(p))
	}
	if len(fields) == 0 {
		return nil, errors.New("Specify a field to modify.")
	}
	res, err := w.s.db.ExecContext(ctx, "UPDATE intents SET "+strings.Join(fields, ",")+" WHERE id=? AND status=?", append(values, i.ID, i.Status)...)
	if err = changedIntent(res, err); err != nil {
		return nil, err
	}
	return object{"id": i.ID, "status": i.Status, "url": url}, nil
}

func (s *Store) searchIntents(ctx context.Context, args string) (any, error) {
	var f struct {
		Keywords, Status string
		Project          int64 `json:"project_id"`
		Offset           int
	}
	if args == "" {
		args = "{}"
	}
	dec := json.NewDecoder(strings.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil || f.Offset < 0 || f.Project < 0 || len(f.Keywords) > 500 {
		return nil, errors.New("Invalid intent search filters.")
	}
	query := "SELECT i.id,i.title,i.status,p.name FROM intents i JOIN projects p ON p.id=i.project_id WHERE (?=0 OR i.project_id=?) AND (?='' OR i.status=lower(?))"
	values := []any{f.Project, f.Project, f.Status, f.Status}
	for _, word := range strings.Fields(f.Keywords) {
		query += " AND instr(lower(i.title||' '||i.goal||' '||i.checkpoint||' '||i.reason),lower(?))>0"
		values = append(values, word)
	}
	rows, err := s.db.QueryContext(ctx, query+" ORDER BY i.id DESC LIMIT 26 OFFSET ?", append(values, f.Offset)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []object{}
	out := object{}
	for rows.Next() {
		if len(items) == 25 {
			out["next_offset"] = f.Offset + 25
			break
		}
		var id int64
		var title, status, project string
		if err := rows.Scan(&id, &title, &status, &project); err != nil {
			return nil, err
		}
		items = append(items, object{"id": id, "title": title, "status": status, "project": project})
	}
	out["intents"] = items
	return out, rows.Err()
}

func changedIntent(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count != 1 {
		return errors.New("Intent changed. Reload its details and try again.")
	}
	return err
}

func (w *Web) queueIntent(ctx context.Context, i Intent, agentID int64, check string) error {
	switch i.Status {
	case "draft", "paused", "blocked":
	default:
		return fmt.Errorf("Cannot queue a %s intent.", i.Status)
	}
	previous := i
	if check == "" {
		check = i.Check
	}
	if i.Agent == "" {
		p, err := w.s.profile(agentID)
		if err != nil || p.Archived || check == "" || len(check) > 3000 {
			return errors.New("Choose an execution agent and enter an acceptance command.")
		}
		i.Agent, i.Profile, i.Check = p.Runtime, p, check
	}
	if i.Check == "" {
		i.Check = check
	}
	if i.Check == "" || len(i.Check) > 3000 {
		return errors.New("Set a valid acceptance command before queuing.")
	}
	if i.Status == "draft" && i.Profile.ID != 0 {
		p, err := w.s.profile(i.Profile.ID)
		if errors.Is(err, sql.ErrNoRows) || p.Archived {
			return errors.New("Restore this agent before queuing the draft.")
		}
		if err != nil {
			return err
		}
		if err = w.s.pinSkills(&p); err != nil {
			return err
		}
		i.Profile = p
	}
	if err := w.s.queueRequirements(i); err != nil {
		return err
	}
	snapshot := ""
	if i.Profile.ID != 0 {
		snapshot = profileSnapshot(i.Profile)
	}
	if i.Attempts >= i.Budget {
		i.Budget = i.Attempts + 4
	}
	res, err := w.s.db.ExecContext(ctx, `UPDATE intents SET status='queued',reason='',due=?,budget=?,agent_profile=?,agent=?,check_cmd=?
 WHERE id=? AND status=? AND budget=? AND agent=? AND check_cmd=? AND coalesce(json_extract(nullif(agent_profile,''),'$.ID'),0)=?`,
		time.Now().Unix(), i.Budget, snapshot, i.Agent, i.Check, i.ID, i.Status, previous.Budget, previous.Agent, previous.Check, previous.Profile.ID)
	if err = changedIntent(res, err); err != nil {
		return err
	}
	if w.scheduler != nil {
		w.scheduler.notify()
	}
	return nil
}
