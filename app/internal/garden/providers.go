package garden

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

type providerResource struct {
	ID             int64
	Name, Endpoint string
	HasKey         bool
	Agents         string
}

func (w *Web) registerProviders(mux *http.ServeMux) {
	mux.HandleFunc("GET /settings/providers", w.auth(w.providersPage))
	mux.HandleFunc("GET /settings/providers/new", w.auth(w.providerPage))
	mux.HandleFunc("GET /settings/providers/{id}", w.auth(w.providerPage))
	mux.HandleFunc("GET /settings/providers/{id}/edit", w.auth(w.providerPage))
	mux.HandleFunc("POST /settings/providers/{id}", w.auth(w.saveProvider))
	mux.HandleFunc("GET /agents/new/provider", w.auth(w.providerAgentPage))
	mux.HandleFunc("GET /settings/providers/{id}/models", w.auth(w.providerModels))
}

func (w *Web) providersPage(rw http.ResponseWriter, _ *http.Request, csrf string) {
	d, err := w.page("providers", csrf)
	if err != nil {
		w.fail(rw, err)
		return
	}
	rows, err := w.s.db.Query("SELECT id,name,endpoint,key_file!='' FROM ai_providers ORDER BY name,id")
	if err != nil {
		w.fail(rw, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var provider providerResource
		if err := rows.Scan(&provider.ID, &provider.Name, &provider.Endpoint, &provider.HasKey); err != nil {
			w.fail(rw, err)
			return
		}
		d.ProviderResources = append(d.ProviderResources, provider)
	}
	if err = rows.Err(); err != nil {
		w.fail(rw, err)
		return
	}
	w.render(rw, 200, d)
}

func (w *Web) providerData(r *http.Request, csrf, page string) (viewData, error) {
	d, err := w.page(page, csrf)
	if err == nil && r.PathValue("id") != "" {
		err = w.s.db.QueryRow("SELECT id,name,endpoint,key_file!='' FROM ai_providers WHERE id=?", idValue(r.PathValue("id"))).
			Scan(&d.Provider.ID, &d.Provider.Name, &d.Provider.Endpoint, &d.Provider.HasKey)
	}
	return d, err
}

func (w *Web) providerPage(rw http.ResponseWriter, r *http.Request, csrf string) {
	page := "provider-detail"
	switch {
	case r.PathValue("id") == "":
		page = "new-provider"
	case strings.HasSuffix(r.URL.Path, "/edit"):
		page = "edit-provider"
	}
	d, err := w.providerData(r, csrf, page)
	if err != nil {
		w.fail(rw, err)
		return
	}
	if page == "provider-detail" {
		err = w.s.db.QueryRow("SELECT COALESCE(group_concat(name, char(10)), '') FROM (SELECT name FROM provider_agents WHERE ai_provider_id=? ORDER BY name,id)", d.Provider.ID).Scan(&d.Provider.Agents)
		if err != nil {
			w.fail(rw, err)
			return
		}
	}
	w.render(rw, 200, d)
}

func (w *Web) saveProvider(rw http.ResponseWriter, r *http.Request, csrf string) {
	page := "new-provider"
	if r.PathValue("id") != "" {
		page = "edit-provider"
	}
	d, err := w.providerData(r, csrf, page)
	if err != nil {
		w.fail(rw, err)
		return
	}
	d.Provider.Name = strings.TrimSpace(r.PostForm.Get("name"))
	d.Provider.Endpoint = strings.TrimSpace(r.PostForm.Get("endpoint"))
	u, err := url.Parse(d.Provider.Endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()))) || d.Provider.Name == "" {
		d.Error = "Enter a name and HTTPS or loopback API base URL."
		w.render(rw, 400, d)
		return
	}
	d.Provider.Endpoint = strings.TrimRight(u.String(), "/")
	id, err := w.s.saveProvider(d.Provider, r.PostForm.Get("key"))
	if err != nil {
		d.Error = "Could not save provider. Use a unique name."
		w.render(rw, 400, d)
		return
	}
	http.Redirect(rw, r, providerURL(id), http.StatusSeeOther)
}

func (s *Store) saveProvider(provider providerResource, key string) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	var previousFile string
	if provider.ID != 0 {
		if err := tx.QueryRow("SELECT key_file FROM ai_providers WHERE id=?", provider.ID).Scan(&previousFile); err != nil {
			return 0, err
		}
	}
	keyFile := previousFile
	if key != "" {
		file, err := os.CreateTemp(s.dir, "provider-key-")
		if err != nil {
			return 0, err
		}
		keyFile = file.Name()
		saved := false
		defer func() {
			if !saved {
				os.Remove(keyFile)
			}
		}()
		_, err = file.WriteString(key)
		if err := errors.Join(err, file.Close()); err != nil {
			return 0, err
		}
		id, err := writeProvider(tx, provider, keyFile)
		saved = err == nil
		if saved && previousFile != "" {
			os.Remove(previousFile)
		}
		return id, err
	}
	return writeProvider(tx, provider, keyFile)
}

func writeProvider(tx *sql.Tx, provider providerResource, keyFile string) (int64, error) {
	id := provider.ID
	if id == 0 {
		result, err := tx.Exec("INSERT INTO ai_providers(name,endpoint,key_file) VALUES(?,?,?)", provider.Name, provider.Endpoint, keyFile)
		if err != nil {
			return 0, err
		}
		id, err = result.LastInsertId()
		if err != nil {
			return 0, err
		}
	} else if _, err := tx.Exec("UPDATE ai_providers SET name=?,endpoint=?,key_file=? WHERE id=?", provider.Name, provider.Endpoint, keyFile, id); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

func (w *Web) providerAgentPage(rw http.ResponseWriter, r *http.Request, csrf string) {
	d, err := w.page("provider-agent", csrf)
	if err == nil {
		d.Providers, err = w.s.assistantOptions("SELECT id,name FROM ai_providers ORDER BY name")
	}
	if err != nil {
		w.fail(rw, err)
		return
	}
	d.ProviderID = idValue(r.URL.Query().Get("provider"))
	if r.URL.Query().Get("provider") == "" && len(d.Providers) == 1 {
		d.ProviderID = d.Providers[0].ID
	}
	status := http.StatusOK
	if r.Method == http.MethodPost {
		d.AgentEdit.Name = r.PostForm.Get("name")
		d.AgentEdit.Model = r.PostForm.Get("model")
		d.AgentEdit.Prompt = r.PostForm.Get("instructions")
		d.ProviderID = idValue(r.PostForm.Get("provider"))
		d.Error = "Enter a unique agent name and model, and select a provider."
		status = http.StatusBadRequest
	}
	w.render(rw, status, d)
}

func (w *Web) providerModels(rw http.ResponseWriter, r *http.Request, _ string) {
	var endpoint, keyFile string
	err := w.s.db.QueryRowContext(r.Context(), "SELECT endpoint,key_file FROM ai_providers WHERE id=?", idValue(r.PathValue("id"))).
		Scan(&endpoint, &keyFile)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(rw, r)
		return
	}
	if err != nil {
		http.Error(rw, "Could not load provider settings.", http.StatusInternalServerError)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, strings.TrimRight(endpoint, "/")+"/models", nil)
	if err != nil {
		http.Error(rw, "Invalid provider endpoint.", http.StatusBadGateway)
		return
	}
	req.Header.Set("Accept", "application/json")
	if keyFile != "" {
		key, err := os.ReadFile(keyFile)
		if err != nil {
			http.Error(rw, "Could not read the provider API key.", http.StatusInternalServerError)
			return
		}
		if token := strings.TrimSpace(string(key)); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}
	client := http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		http.Error(rw, "Could not reach the provider.", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		http.Error(rw, "The provider rejected the model list request.", http.StatusBadGateway)
		return
	}
	var catalog struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&catalog); err != nil || catalog.Data == nil {
		http.Error(rw, "The provider returned an invalid model list.", http.StatusBadGateway)
		return
	}
	models := make([]string, 0, len(catalog.Data))
	for _, model := range catalog.Data {
		if id := strings.TrimSpace(model.ID); id != "" {
			models = append(models, id)
		}
	}
	slices.Sort(models)
	rw.Header().Set("Content-Type", "application/json")
	rw.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(rw).Encode(slices.Compact(models))
}
