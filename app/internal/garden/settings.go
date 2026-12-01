package garden

import (
	"database/sql"
	"errors"
	"net/http"
	"os"
	"regexp"
	"strings"
)

type mcpConnection struct {
	Name, Endpoint    string
	Enabled, HasToken bool
}

var mcpConnectionName = regexp.MustCompile("^[a-z0-9][a-z0-9_-]{0,63}$")
var mcpBearerToken = regexp.MustCompile("^[A-Za-z0-9._~+/-]+=*$")

func (w *Web) settingsPage(rw http.ResponseWriter, r *http.Request, csrf string) {
	if r.URL.Path == "/settings/mcp/new" || r.PathValue("name") != "" {
		w.mcpConnectionPage(rw, r, csrf)
		return
	}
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
	if page == "mcp-list" {
		rows, err := w.s.db.QueryContext(r.Context(), "SELECT name, endpoint, enabled FROM mcp_resources WHERE endpoint IS NOT NULL ORDER BY name")
		if err != nil {
			w.fail(rw, err)
			return
		}
		defer rows.Close()
		for rows.Next() {
			var c mcpConnection
			if err := rows.Scan(&c.Name, &c.Endpoint, &c.Enabled); err != nil {
				w.fail(rw, err)
				return
			}
			d.MCPConnections = append(d.MCPConnections, c)
		}
		if err := rows.Err(); err != nil {
			w.fail(rw, err)
			return
		}
	}
	w.render(rw, 200, d)
}

func (w *Web) mcpConnectionPage(rw http.ResponseWriter, r *http.Request, csrf string) {
	name := r.PathValue("name")
	if r.Method == http.MethodPost && name == "" {
		w.addMCPConnection(rw, r)
		return
	}
	page := "mcp-new"
	if name != "" {
		page = "mcp-connection"
		if r.URL.Path == "/settings/mcp/connections/"+name+"/edit" {
			page = "mcp-connection-edit"
		}
	}
	d, err := w.page(page, csrf)
	if err == nil && name != "" {
		err = w.s.db.QueryRowContext(r.Context(), "SELECT name, endpoint, enabled FROM mcp_resources WHERE name=? AND endpoint IS NOT NULL", name).Scan(&d.MCPConnection.Name, &d.MCPConnection.Endpoint, &d.MCPConnection.Enabled)
		if errors.Is(err, sql.ErrNoRows) {
			http.NotFound(rw, r)
			return
		}
	}
	if err != nil {
		w.fail(rw, err)
		return
	}
	if r.Method == http.MethodPost {
		w.updateMCPConnection(rw, r, d.MCPConnection)
		return
	}
	if page == "mcp-connection-edit" {
		c, err := w.s.credential("mcp", name)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			w.fail(rw, err)
			return
		}
		d.MCPConnection.HasToken = c.Secret != "" && c.Endpoint == d.MCPConnection.Endpoint
	}
	w.render(rw, 200, d)
}

func (w *Web) updateMCPConnection(rw http.ResponseWriter, r *http.Request, c mcpConnection) {
	action := r.PostForm.Get("action")
	if action != "enable" && action != "disable" {
		http.Error(rw, "Invalid MCP action.", 400)
		return
	}
	token := strings.TrimSpace(r.PostForm.Get("token"))
	if token != "" && !validMCPToken(token) {
		http.Error(rw, "Enter a valid bearer token.", 400)
		return
	}
	tx, err := w.s.db.BeginTx(r.Context(), nil)
	if err != nil {
		w.fail(rw, err)
		return
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(r.Context(), "UPDATE mcp_resources SET enabled=? WHERE name=? AND endpoint IS NOT NULL", action == "enable", c.Name); err != nil {
		w.fail(rw, err)
		return
	}
	if token != "" {
		if err := w.s.saveMCPCredential(c.Name, c.Endpoint, token); err != nil {
			w.fail(rw, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		w.fail(rw, err)
		return
	}
	http.Redirect(rw, r, "/settings/mcp/connections/"+c.Name, 303)
}

func validMCPToken(token string) bool {
	return len(token) <= 4096 && mcpBearerToken.MatchString(token)
}

func (s *Store) saveMCPCredential(name, endpoint, token string) error {
	return s.saveCredential("mcp", runtimeCredential{
		credentialInfo: credentialInfo{Provider: name, Endpoint: endpoint, Header: "authorization"},
		Secret:         token,
	})
}

func (w *Web) addMCPConnection(rw http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.PostForm.Get("name"))
	endpoint := strings.TrimSpace(r.PostForm.Get("endpoint"))
	if !mcpConnectionName.MatchString(name) || name == "internal" {
		http.Error(rw, "Use lowercase letters, numbers, hyphens, or underscores for the connection name. Internal is reserved.", 400)
		return
	}
	if _, err := credentialEndpoint(endpoint); err != nil || len(endpoint) > 2048 {
		http.Error(rw, "Enter an HTTPS MCP endpoint without credentials, a query, or a fragment.", 400)
		return
	}
	token := strings.TrimSpace(r.PostForm.Get("token"))
	if token != "" && !validMCPToken(token) {
		http.Error(rw, "Enter a valid bearer token.", 400)
		return
	}
	tx, err := w.s.db.BeginTx(r.Context(), nil)
	if err != nil {
		w.fail(rw, err)
		return
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(r.Context(), "INSERT INTO mcp_resources(name, endpoint) VALUES(?, ?) ON CONFLICT(name) DO NOTHING", name, endpoint)
	if err != nil {
		w.fail(rw, err)
		return
	}
	added, err := result.RowsAffected()
	if err != nil {
		w.fail(rw, err)
		return
	}
	if added == 0 {
		http.Error(rw, "An MCP connection with that name already exists.", 409)
		return
	}
	if token != "" {
		if err := w.s.saveMCPCredential(name, endpoint, token); err != nil {
			w.fail(rw, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		w.fail(rw, err)
		return
	}
	http.Redirect(rw, r, "/settings/mcp/connections/"+name, 303)
}
