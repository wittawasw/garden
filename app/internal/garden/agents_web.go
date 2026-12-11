package garden

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type runtimeView struct {
	agentRuntime
	Label, Status, HostNames string
	Registered               bool
	Credentials              []credentialInfo
}

func (w *Web) registerAgents(mux *http.ServeMux) {
	mux.HandleFunc("GET /agents", w.auth(w.agentsPage))
	mux.HandleFunc("GET /agents/runtimes/{kind}", w.auth(w.runtimePage))
	mux.HandleFunc("POST /agents/runtimes/{kind}", w.auth(w.saveRuntime))
	mux.HandleFunc("POST /agents/runtimes/{kind}/credentials", w.auth(w.saveCredential))
	mux.HandleFunc("POST /agents/runtimes/codex/sign-in", w.auth(w.signInCodex))
	mux.HandleFunc("GET /agents/runtimes/codex/sign-in", w.auth(w.codexSignInStatus))
	mux.HandleFunc("GET /agents/new", w.auth(w.newAgentPage))
	mux.HandleFunc("POST /agents/new", w.auth(w.saveAgent))
	mux.HandleFunc("GET /agents/{id}", w.auth(w.agentDetail))
	mux.HandleFunc("GET /agents/edit/{id}", w.auth(w.agentPage))
	mux.HandleFunc("POST /agents/{id}", w.auth(w.saveAgent))
	mux.HandleFunc("POST /agents/archive/{id}", w.auth(w.archiveAgent))
	mux.HandleFunc("POST /projects/{id}/agent-env", w.auth(w.saveProjectEnv))
}

func (w *Web) Close() { w.codexLogin.close() }

func (w *Web) runtimeView(kind string) (runtimeView, error) {
	view := runtimeView{Label: runtimeLabel(kind)}
	if view.Label == "" {
		return view, sql.ErrNoRows
	}
	r, err := w.s.runtime(kind)
	if errors.Is(err, sql.ErrNoRows) {
		view.agentRuntime = agentRuntime{Kind: kind, Binary: w.scheduler.binary(kind), AuthMode: "chatgpt", Config: "{}"}
		return view, nil
	}
	view.agentRuntime, view.Registered = r, err == nil
	return view, err
}

func (w *Web) runtimeViews() ([]runtimeView, error) {
	var runtimes []runtimeView
	for _, kind := range []string{"codex", "opencode"} {
		runtime, err := w.runtimeView(kind)
		if err != nil {
			return nil, err
		}
		runtimes = append(runtimes, runtime)
	}
	return runtimes, nil
}

func (w *Web) agentsPage(rw http.ResponseWriter, _ *http.Request, csrf string) {
	d, err := w.page("agents", csrf)
	if err == nil {
		d.Agents, err = w.s.profiles(true)
	}
	if err != nil {
		w.fail(rw, err)
		return
	}
	w.render(rw, 200, d)
}

func (w *Web) renderRuntime(rw http.ResponseWriter, r *http.Request, csrf string, status int, message string) {
	d, err := w.page("runtime", csrf)
	if err == nil {
		d.Runtime, err = w.runtimeView(r.PathValue("kind"))
	}
	if err == nil && d.Runtime.Registered {
		d.Runtime.Credentials, err = w.s.credentialList(d.Runtime.Kind)
		if d.Runtime.Kind == "codex" {
			d.Login = w.codexLogin.status()
			if d.Runtime.AuthMode == "chatgpt" {
				d.Runtime.Status = w.codexStatus(r.Context(), d.Runtime.agentRuntime)
			}
		}
	}
	if err != nil {
		w.fail(rw, err)
		return
	}
	if r.URL.Query().Get("saved") == "credential" {
		d.Notice = "Credential saved."
	}
	if r.URL.Query().Get("saved") == "runtime" {
		d.Notice = "Runtime saved."
	}
	d.Error = message
	w.render(rw, status, d)
}

func (w *Web) runtimePage(rw http.ResponseWriter, r *http.Request, csrf string) {
	w.renderRuntime(rw, r, csrf, 200, "")
}

func (w *Web) codexStatus(parent context.Context, r agentRuntime) string {
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	launch, err := w.s.launch(ctx, r, Project{}, "")
	if err != nil {
		return "Codex CLI unavailable"
	}
	defer launch.close()
	if err := launch.command(ctx, "login", "status").Run(); err != nil {
		return "ChatGPT sign-in required"
	}
	return "Signed in"
}

func (w *Web) saveRuntime(rw http.ResponseWriter, r *http.Request, csrf string) {
	kind := r.PathValue("kind")
	if runtimeLabel(kind) == "" {
		http.NotFound(rw, r)
		return
	}
	runtime := agentRuntime{Kind: kind, Binary: strings.TrimSpace(r.PostForm.Get("binary")), AuthMode: "chatgpt", Config: "{}"}
	resolved, err := resolveBinary(runtime.Binary)
	if err != nil {
		var hosted bool
		lookupErr := w.s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM host_runtimes WHERE kind=? AND enabled)", kind).Scan(&hosted)
		if lookupErr != nil {
			w.fail(rw, lookupErr)
			return
		}
		if !hosted || runtime.Binary != kind {
			w.renderRuntime(rw, r, csrf, 400, err.Error())
			return
		}
	} else {
		runtime.Binary = resolved
	}
	if kind == "codex" {
		runtime.AuthMode = r.PostForm.Get("auth_mode")
		if runtime.AuthMode != "chatgpt" && runtime.AuthMode != "api" {
			w.renderRuntime(rw, r, csrf, 400, "Select a Codex authentication method.")
			return
		}
		err = w.s.saveRuntime(runtime)
	} else {
		runtime.AuthMode = "provider"
		runtime.Config = strings.TrimSpace(r.PostForm.Get("config"))
		config, parseErr := cleanOpenCodeConfig(runtime.Config)
		if parseErr != nil {
			w.renderRuntime(rw, r, csrf, 400, parseErr.Error())
			return
		}
		err = w.s.saveOpenCodeRuntime(runtime, config)
	}
	if err != nil {
		var invalid configCredentialError
		if errors.As(err, &invalid) {
			w.renderRuntime(rw, r, csrf, 400, invalid.Error())
			return
		}
		w.fail(rw, err)
		return
	}
	http.Redirect(rw, r, "/agents/runtimes/"+kind+"?saved=runtime", 303)
}

func (w *Web) saveCredential(rw http.ResponseWriter, r *http.Request, csrf string) {
	kind := r.PathValue("kind")
	if _, err := w.s.runtime(kind); err != nil {
		w.fail(rw, err)
		return
	}
	c := runtimeCredential{
		credentialInfo: credentialInfo{
			Provider: strings.TrimSpace(r.PostForm.Get("provider")), Endpoint: strings.TrimSpace(r.PostForm.Get("endpoint")),
			Header: r.PostForm.Get("header"), Updated: time.Now().Unix(),
		},
		Secret: strings.TrimSpace(r.PostForm.Get("secret")),
	}
	if kind == "codex" {
		c.Provider, c.Endpoint, c.Header = "openai", "https://api.openai.com/v1", "bearer"
	}
	if !skillName.MatchString(c.Provider) || (c.Header != "bearer" && c.Header != "x-api-key") ||
		c.Secret == "" || len(c.Secret) > 4096 || strings.IndexFunc(c.Secret, func(r rune) bool { return r <= 32 || r == 127 }) >= 0 {
		w.renderRuntime(rw, r, csrf, 400, "Enter a provider ID, authentication header, and key or token.")
		return
	}
	target, err := credentialEndpoint(c.Endpoint)
	if err != nil {
		w.renderRuntime(rw, r, csrf, 400, err.Error())
		return
	}
	c.Endpoint = target.String()
	if err := c.validate(r.Context()); err != nil {
		w.renderRuntime(rw, r, csrf, 400, err.Error())
		return
	}
	if err := w.s.saveCredential(kind, c); err != nil {
		w.fail(rw, err)
		return
	}
	http.Redirect(rw, r, "/agents/runtimes/"+kind+"?saved=credential", 303)
}

func (w *Web) signInCodex(rw http.ResponseWriter, r *http.Request, _ string) {
	runtime, err := w.s.runtime("codex")
	if err != nil {
		w.fail(rw, err)
		return
	}
	runtime.AuthMode = "chatgpt"
	launch, err := w.s.launch(r.Context(), runtime, Project{}, "")
	if err != nil {
		w.fail(rw, err)
		return
	}
	flow := "chatgpt"
	if r.PostForm.Get("flow") == "device" {
		flow = "chatgptDeviceCode"
	}
	w.codexLogin.start(launch, flow)
	http.Redirect(rw, r, "/agents/runtimes/codex", 303)
}

func (w *Web) codexSignInStatus(rw http.ResponseWriter, _ *http.Request, _ string) {
	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(w.codexLogin.status())
}

func (w *Web) agentForm(r *http.Request, csrf string) (viewData, error) {
	d, err := w.page("agent", csrf)
	if err != nil {
		return d, err
	}
	kind := r.URL.Query().Get("runtime")
	if rawID := r.PathValue("id"); rawID != "" {
		d.AgentEdit, err = w.s.profile(idValue(rawID))
		if err != nil {
			return d, err
		}
		kind = d.AgentEdit.Runtime
	}
	d.Runtime, err = w.runtimeView(kind)
	if err != nil {
		return d, err
	}
	if !d.Runtime.Registered {
		return d, sql.ErrNoRows
	}
	d.AgentEdit.Runtime = kind
	if r.Method == http.MethodPost {
		d.AgentEdit.Name = strings.TrimSpace(r.PostForm.Get("name"))
		d.AgentEdit.Prompt = strings.TrimSpace(r.PostForm.Get("prompt"))
		d.AgentEdit.Managed = strings.Join(r.PostForm["managed"], "\n")
		d.AgentEdit.Skills = r.PostForm.Get("skills")
		d.AgentEdit.Model = r.PostForm.Get("model")
	}
	d.Library, err = w.s.library()
	if err != nil {
		return d, err
	}
	d.Models, err = w.s.runtimeModels(r.Context(), d.Runtime.agentRuntime)
	if err != nil {
		d.Notice = err.Error()
	} else if len(d.Models) == 0 {
		d.Notice = "This runtime returned no models."
	}
	return d, nil
}

func (w *Web) newAgentPage(rw http.ResponseWriter, r *http.Request, csrf string) {
	if r.URL.Query().Get("runtime") != "" {
		w.agentPage(rw, r, csrf)
		return
	}
	d, err := w.page("agent-runtime", csrf)
	if err != nil {
		w.fail(rw, err)
		return
	}
	runtimes, err := w.runtimeViews()
	if err != nil {
		w.fail(rw, err)
		return
	}
	hosts, err := w.s.runtimeHostNames(r.Context())
	if err != nil {
		w.fail(rw, err)
		return
	}
	for _, runtime := range runtimes {
		if runtime.Registered {
			runtime.HostNames = strings.Join(hosts[runtime.Kind], ", ")
			if runtime.HostNames == "" {
				runtime.HostNames = "Garden server"
			}
			d.Runtimes = append(d.Runtimes, runtime)
		}
	}
	w.render(rw, http.StatusOK, d)
}

func (w *Web) agentDetail(rw http.ResponseWriter, r *http.Request, csrf string) {
	d, err := w.page("agent-detail", csrf)
	if err == nil {
		d.AgentEdit, err = w.s.profile(idValue(r.PathValue("id")))
	}
	if err != nil {
		w.fail(rw, err)
		return
	}
	w.render(rw, 200, d)
}

func (w *Web) agentPage(rw http.ResponseWriter, r *http.Request, csrf string) {
	d, err := w.agentForm(r, csrf)
	if err != nil {
		w.fail(rw, err)
		return
	}
	w.render(rw, 200, d)
}

func (w *Web) saveAgent(rw http.ResponseWriter, r *http.Request, csrf string) {
	d, err := w.agentForm(r, csrf)
	if err != nil {
		w.fail(rw, err)
		return
	}
	p := d.AgentEdit
	p.Skills, err = normalizeNames(p.Skills, skillName.MatchString)
	if err == nil {
		p.Managed, err = normalizeNames(p.Managed, managedName.MatchString)
	}
	if err == nil {
		err = w.s.pinSkills(&p)
	}
	switch {
	case err != nil:
		d.Error = err.Error()
	case p.Name == "" || len(p.Name) > 120 || len(p.Prompt) > 16000:
		d.Error = "Enter an agent name of up to 120 bytes and instructions of up to 16,000 bytes."
	case !d.hasModel():
		d.Error = "Choose a model from this runtime."
	}
	if d.Error != "" {
		w.render(rw, 400, d)
		return
	}
	if _, err = w.s.saveProfile(p); err != nil {
		w.fail(rw, err)
		return
	}
	http.Redirect(rw, r, "/agents", 303)
}

func (d viewData) hasModel() bool {
	for _, model := range d.Models {
		if model == d.AgentEdit.Model {
			return true
		}
	}
	return false
}

func (w *Web) archiveAgent(rw http.ResponseWriter, r *http.Request, _ string) {
	id := idValue(r.PathValue("id"))
	if _, err := w.s.profile(id); err != nil {
		w.fail(rw, err)
		return
	}
	if _, err := w.s.db.Exec("UPDATE ai_agents SET archived=? WHERE id=?", r.PostForm.Get("action") != "restore", id); err != nil {
		w.fail(rw, err)
		return
	}
	http.Redirect(rw, r, "/agents", 303)
}

func (w *Web) saveProjectEnv(rw http.ResponseWriter, r *http.Request, _ string) {
	id := idValue(r.PathValue("id"))
	names, err := normalizeNames(r.PostForm.Get("agent_env"), projectEnvName)
	if err != nil {
		http.Error(rw, err.Error(), 400)
		return
	}
	// Older clients submit the entire OpenCode .env selection at once.
	tx, err := w.s.db.Begin()
	if err != nil {
		w.fail(rw, err)
		return
	}
	defer tx.Rollback()
	var exists int
	if err = tx.QueryRow("SELECT 1 FROM projects WHERE id=?", id).Scan(&exists); err != nil {
		w.fail(rw, err)
		return
	}
	if _, err = tx.Exec("DELETE FROM project_variables WHERE project_id=? AND scope='opencode' AND secret_file=''", id); err != nil {
		w.fail(rw, err)
		return
	}
	for _, name := range strings.Fields(names) {
		if _, err = tx.Exec("INSERT INTO project_variables(project_id,name,scope,secret_file) VALUES(?,?,'opencode','') ON CONFLICT(project_id,name) DO NOTHING", id, name); err != nil {
			w.fail(rw, err)
			return
		}
	}
	if err = tx.Commit(); err != nil {
		w.fail(rw, err)
		return
	}
	http.Redirect(rw, r, "/projects/"+strconv.FormatInt(id, 10), 303)
}

func agentFormURL(p agentProfile) string {
	if p.ID != 0 {
		return agentURL(p.ID)
	}
	return "/agents/new?runtime=" + p.Runtime
}
