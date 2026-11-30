package garden

import "net/http"

func (w *Web) settingsPage(rw http.ResponseWriter, r *http.Request, csrf string) {
	page := "settings"
	switch r.URL.Path {
	case "/settings/mcp":
		page = "mcp-list"
	case "/settings/mcp/internal":
		page = "mcp-detail"
	case "/settings/mcp/internal/edit":
		page = "mcp-edit"
	}
	if r.Method == http.MethodPost {
		action := r.PostForm.Get("action")
		if action != "enable" && action != "disable" {
			http.Error(rw, "Invalid MCP action.", 400)
			return
		}
		enabled := action == "enable"
		result, err := w.s.db.Exec("UPDATE mcp_resources SET enabled=? WHERE name='internal' AND (? OR NOT EXISTS(SELECT 1 FROM assistant_settings WHERE id=1 AND enabled=1))", enabled, enabled)
		if err != nil {
			w.fail(rw, err)
			return
		}
		changed, err := result.RowsAffected()
		if err != nil {
			w.fail(rw, err)
			return
		}
		if changed == 0 {
			http.Error(rw, "Disable Garden Assistant before disabling Internal MCP.", 409)
			return
		}
		http.Redirect(rw, r, "/settings/mcp/internal", 303)
		return
	}
	d, err := w.page(page, csrf)
	if err == nil && page != "settings" {
		err = w.s.db.QueryRow("SELECT enabled,EXISTS(SELECT 1 FROM assistant_settings WHERE id=1 AND enabled=1) FROM mcp_resources WHERE name='internal'").Scan(&d.MCPEnabled, &d.AssistantEnabled)
		d.MCPTools = gardenTools
	}
	if err != nil {
		w.fail(rw, err)
		return
	}
	w.render(rw, 200, d)
}
