package garden

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

//go:embed templates/*.html static/*
var assets embed.FS

var views = template.Must(template.New("garden").Funcs(template.FuncMap{
	"time": func(sec int64) string { return time.Unix(sec, 0).Format("Jan 2, 2006 · 15:04 MST") },
	"label": func(status string) string {
		switch status {
		case "complete":
			return "Verified"
		case "blocked", "review-blocked":
			return "Needs attention"
		case "interrupted":
			return "Recovery needed"
		case "integration-blocked":
			return "Integration blocked"
		case "retry":
			return "Retry queued"
		case "quota":
			return "Quota hold"
		default:
			if status == "" {
				return ""
			}
			return strings.ToUpper(status[:1]) + status[1:]
		}
	},
	"attemptActions": func(attempt Attempt, csrf string, configured bool) viewData {
		return viewData{ReviewAttempt: attempt, CSRF: csrf, GitHubConfigured: configured}
	},
	"indexOrNil": func(items []Attempt) *Attempt {
		if len(items) == 0 {
			return nil
		}
		return &items[0]
	},
	"active":       func(status string) bool { return status == "running" || status == "pausing" || status == "cancelling" },
	"runtimeLabel": runtimeLabel,
	"selectedSkill": func(names, name string) bool {
		for _, n := range strings.Fields(names) {
			if n == name {
				return true
			}
		}
		return false
	},
}).ParseFS(assets, "templates/*.html"))

type Web struct {
	github       githubApp
	githubCreate sync.Mutex
	s            *Store
	username     string
	password     []byte
	activeChats  sync.Map
	hostFinish   sync.Mutex
	picker       sync.Mutex
	mcpDiscovery sync.Map
}

func NewWeb(s *Store, username, password string) (*Web, error) {
	if strings.TrimSpace(username) == "" || len(password) < 8 || len(password) > 72 {
		return nil, errors.New("set GARDEN_USERNAME and GARDEN_PASSWORD (8 to 72 bytes)")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return nil, err
	}
	return &Web{s: s, username: username, password: hash}, nil
}

type viewData struct {
	ReviewAttempt                                   Attempt
	GitHubConfigured, WaitingForHost                bool
	Hosts                                           []hostView
	HostedRuntimes                                  []resourceRow
	Host                                            hostView
	Pairing                                         string
	Chats                                           []assistantOption
	ChatID                                          int64
	Turns                                           []assistantTurn
	Resource                                        resourcePage
	Provider                                        providerResource
	ProviderResources                               []providerResource
	ProviderID                                      int64
	AssistantPrompt                                 string
	AssistantAgentID                                int64
	AssistantAgentGroups                            []assistantAgentGroup
	MCPEnabled, AssistantEnabled                    bool
	MCPTools                                        []gardenTool
	MCPConnections                                  []mcpConnection
	MCPConnection                                   mcpConnection
	SkillView, SkillSource                          string
	Providers                                       []assistantOption
	Library                                         []librarySkill
	Skill                                           librarySkill
	Variables                                       []projectVariable
	Page, CSRF, Error, QueueHold, Worktree          string
	Projects                                        []Project
	Project                                         Project
	Intents                                         []Intent
	Intent                                          Intent
	Attempts                                        []Attempt
	Running, Queued, NeedsAttention, Verified, Done int
	LastOutput                                      string
	Notice                                          string
	Runtimes                                        []runtimeView
	Runtime                                         runtimeView
	AgentEdit                                       agentProfile
	Agents                                          []agentProfile
	Models                                          []string
	Login                                           codexLoginAttempt
	CodexUsage                                      codexUsageView
	CodexHold                                       *codexHold
	RegisteredRuntimes                              []Runtime
	CustomRuntime                                   Runtime
	CodexAttempts, CodexIntents                     int
	ShowCodexUsage                                  bool
}

func (d viewData) SettingsSection() string {
	switch d.Page {
	case "hosts", "host-login":
		return "Hosts"
	case "settings":
		return "General"
	case "assistant-settings":
		return "Assistant"
	case "agents", "agent", "agent-runtime", "agent-detail", "provider-agent":
		return "Agents"
	case "runtime", "runtimes", "new-runtime", "new-custom-runtime", "runtime-detail", "custom-runtime", "edit-runtime", "codex-usage":
		return "Runtimes"
	case "providers", "provider-detail", "new-provider", "edit-provider":
		return "Providers"
	case "skills":
		return "Skills"
	case "mcp-list", "mcp-detail", "mcp-edit", "mcp-new", "mcp-connection", "mcp-connection-edit":
		return "MCP"
	}
	return ""
}

func (w *Web) Register(mux *http.ServeMux) {
	static, _ := fs.Sub(assets, "static")
	mux.Handle("GET /garden-assets/", http.StripPrefix("/garden-assets/", http.FileServer(http.FS(static))))
	mux.HandleFunc("GET /login", func(rw http.ResponseWriter, r *http.Request) { w.render(rw, 200, viewData{Page: "login"}) })
	mux.HandleFunc("POST /login", w.login)
	mux.HandleFunc("GET /{$}", w.auth(w.dashboard))
	mux.HandleFunc("GET /projects/{id}", w.auth(w.dashboard))
	mux.HandleFunc("GET /projects/new", w.auth(w.newProject))
	mux.HandleFunc("POST /projects/choose-directory", w.auth(w.chooseProjectDirectory))
	mux.HandleFunc("POST /projects", w.auth(w.createProject))
	mux.HandleFunc("GET /intents/new", w.auth(w.newIntent))
	mux.HandleFunc("POST /intents", w.auth(w.createIntent))
	mux.HandleFunc("GET /intents/{id}", w.auth(w.detail))
	mux.HandleFunc("POST /intents/{id}/control", w.auth(w.control))
	mux.HandleFunc("POST /intents/{id}/checkpoint", w.auth(w.checkpoint))
	mux.HandleFunc("GET /intents/{id}/image", w.auth(w.image))
	mux.HandleFunc("GET /intents/{id}/live", w.auth(w.live))
	mux.HandleFunc("GET /runs/{id}/log", w.auth(w.logfile))
	mux.HandleFunc("POST /logout", w.auth(w.logout))
	for _, route := range []string{"GET /settings", "GET /settings/mcp", "POST /settings/mcp", "GET /settings/mcp/new", "POST /settings/mcp/new", "GET /settings/mcp/connections/{name}", "GET /settings/mcp/connections/{name}/edit", "POST /settings/mcp/connections/{name}", "GET /settings/mcp/internal", "GET /settings/mcp/internal/edit", "POST /settings/mcp/internal"} {
		mux.HandleFunc(route, w.auth(w.settingsPage))
	}
	w.registerAssistant(mux)
	w.registerProviders(mux)
	w.registerAgents(mux)
	w.registerHosts(mux)
	mux.HandleFunc("GET /runs/{id}/pull-request", w.auth(w.redirectPullRequest))
	mux.HandleFunc("POST /intents/{id}", w.auth(w.intentPullRequest))
	mux.HandleFunc("POST /webhooks/github", w.githubWebhook)
	mux.HandleFunc("GET /skills/library/new", w.auth(w.skillsPage))
	mux.HandleFunc("GET /skills/{name}/edit", w.auth(w.skillsPage))
	for _, method := range []string{"GET", "POST"} {
		for _, route := range []string{"/skills", "/skills/{name}"} {
			mux.HandleFunc(method+" "+route, w.auth(w.skillsPage))
		}
		mux.HandleFunc(method+" /projects/{id}/variables", w.auth(w.variablePage))
	}
	mux.HandleFunc("GET /ai-agents", w.auth(w.agentsPage))
	mux.HandleFunc("GET /agents/runtime", w.auth(w.runtimes))
	mux.HandleFunc("GET /runtimes", w.auth(w.runtimes))
	mux.HandleFunc("GET /runtimes/new", w.auth(w.newRuntime))
	mux.HandleFunc("GET /runtimes/{kind}", w.auth(w.runtimeDetail))
	mux.HandleFunc("GET /runtimes/custom/{id}", w.auth(w.customRuntimePage))
	mux.HandleFunc("GET /runtimes/custom/{id}/edit", w.auth(w.customRuntimePage))
	mux.HandleFunc("POST /runtimes/custom/{id}", w.auth(w.createRuntime))
	mux.HandleFunc("POST /runtimes", w.auth(w.createRuntime))
	mux.HandleFunc("GET /agents/codex/usage", w.auth(w.codexUsagePage))
	mux.HandleFunc("POST /agents/codex/usage/redeem", w.auth(w.redeemCodexReset))
	mux.HandleFunc("POST /agents/codex/usage/release", w.auth(w.releaseCodexQuota))
}

func (w *Web) render(rw http.ResponseWriter, status int, data viewData) {
	data.Resource = data.resourcePage()
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.Header().Set("Cache-Control", "no-store")
	rw.Header().Set("X-Content-Type-Options", "nosniff")
	rw.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	rw.WriteHeader(status)
	if err := views.ExecuteTemplate(rw, "layout", data); err != nil {
		log.Printf("render Garden: %v", err)
	}
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func sameOrigin(r *http.Request) bool {
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && strings.EqualFold(u.Host, r.Host) && (u.Scheme == "http" || u.Scheme == "https")
}

func (w *Web) auth(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Cache-Control", "no-store")
		rw.Header().Set("X-Content-Type-Options", "nosniff")
		cookie, err := r.Cookie("garden_session")
		if err != nil {
			http.Redirect(rw, r, "/login", http.StatusSeeOther)
			return
		}
		var exists int
		err = w.s.db.QueryRow("SELECT 1 FROM sessions WHERE token=? AND expires>?", hashToken(cookie.Value), time.Now().Unix()).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			http.Redirect(rw, r, "/login", http.StatusSeeOther)
			return
		}
		if err != nil {
			w.fail(rw, err)
			return
		}
		csrf := hashToken("garden-form:" + cookie.Value)
		if r.Method == http.MethodPost {
			if !sameOrigin(r) {
				http.Error(rw, "Cross-origin request", 403)
				return
			}
			r.Body = http.MaxBytesReader(rw, r.Body, 9<<20)
			if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
				if err = r.ParseMultipartForm(8 << 20); err != nil {
					http.Error(rw, "Invalid form or upload exceeds 8 MB", 400)
					return
				}
				defer r.MultipartForm.RemoveAll()
			} else if err = r.ParseForm(); err != nil {
				http.Error(rw, "Invalid form", 400)
				return
			}
			if subtle.ConstantTimeCompare([]byte(csrf), []byte(r.PostForm.Get("csrf"))) != 1 {
				http.Error(rw, "Invalid form token", 403)
				return
			}
		}
		next(rw, r, csrf)
	}
}

func (w *Web) login(rw http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		http.Error(rw, "Cross-origin request", 403)
		return
	}
	r.Body = http.MaxBytesReader(rw, r.Body, 8<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(rw, "Invalid form", 400)
		return
	}
	passwordErr := bcrypt.CompareHashAndPassword(w.password, []byte(r.PostForm.Get("password")))
	if passwordErr != nil || subtle.ConstantTimeCompare([]byte(w.username), []byte(r.PostForm.Get("username"))) != 1 {
		w.render(rw, 401, viewData{Page: "login", Error: "Username or password is incorrect."})
		return
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		w.fail(rw, err)
		return
	}
	token := hex.EncodeToString(raw[:])
	now := time.Now()
	_, _ = w.s.db.Exec("DELETE FROM sessions WHERE expires<=?", now.Unix())
	if _, err := w.s.db.Exec("INSERT INTO sessions(token,expires) VALUES(?,?)", hashToken(token), now.Add(7*24*time.Hour).Unix()); err != nil {
		w.fail(rw, err)
		return
	}
	http.SetCookie(rw, &http.Cookie{Name: "garden_session", Value: token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil, MaxAge: 7 * 24 * 60 * 60})
	http.Redirect(rw, r, "/", http.StatusSeeOther)
}

func (w *Web) logout(rw http.ResponseWriter, r *http.Request, _ string) {
	cookie, _ := r.Cookie("garden_session")
	if _, err := w.s.db.Exec("DELETE FROM sessions WHERE token=?", hashToken(cookie.Value)); err != nil {
		w.fail(rw, err)
		return
	}
	http.SetCookie(rw, &http.Cookie{Name: "garden_session", Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil})
	http.Redirect(rw, r, "/login", http.StatusSeeOther)
}

func (w *Web) fail(rw http.ResponseWriter, err error) {
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(rw, "Not found", 404)
		return
	}
	log.Printf("Garden request: %v", err)
	http.Error(rw, "Garden could not complete this request", 500)
}

func idValue(raw string) int64 {
	id, _ := strconv.ParseInt(raw, 10, 64)
	if id < 0 {
		return 0
	}
	return id
}

func (w *Web) page(page, csrf string) (viewData, error) {
	projects, err := w.s.projects()
	data := viewData{Page: page, CSRF: csrf, Projects: projects}
	if err != nil {
		return data, err
	}
	var hold int64
	err = w.s.db.QueryRow("SELECT id FROM intents WHERE status='interrupted' ORDER BY id LIMIT 1").Scan(&hold)
	if err == nil {
		data.QueueHold = fmt.Sprint(hold)
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	if err == nil {
		data.CodexHold, err = w.s.codexQuotaHold()
	}
	return data, err
}

func (w *Web) dashboard(rw http.ResponseWriter, r *http.Request, csrf string) {
	d, err := w.page("dashboard", csrf)
	if err != nil {
		w.fail(rw, err)
		return
	}
	if raw := r.PathValue("id"); raw != "" {
		for _, p := range d.Projects {
			if p.ID == idValue(raw) {
				d.Project = p
				break
			}
		}
		if d.Project.ID == 0 {
			w.fail(rw, sql.ErrNoRows)
			return
		}
	}
	d.Intents, err = w.s.intents(d.Project.ID)
	if err != nil {
		w.fail(rw, err)
		return
	}
	for _, i := range d.Intents {
		switch i.Status {
		case "running", "pausing", "cancelling":
			d.Running++
		case "queued":
			d.Queued++
		case "blocked", "review-blocked", "interrupted", "paused":
			d.NeedsAttention++
		case "complete":
			d.Verified++
		case "done":
			d.Done++
		}
	}
	w.render(rw, 200, d)
}

func (w *Web) newProject(rw http.ResponseWriter, r *http.Request, csrf string) {
	d, err := w.page("project", csrf)
	if err != nil {
		w.fail(rw, err)
		return
	}
	w.render(rw, 200, d)
}

func (w *Web) createProject(rw http.ResponseWriter, r *http.Request, csrf string) {
	d, err := w.page("project", csrf)
	if err != nil {
		w.fail(rw, err)
		return
	}
	d.Project.Name = strings.TrimSpace(r.PostForm.Get("name"))
	d.Project.Path = r.PostForm.Get("path")
	if d.Project.Name == "" || len(d.Project.Name) > 120 || !filepath.IsAbs(d.Project.Path) {
		d.Error = "Enter a project name and an absolute repository path."
	} else {
		out, gitErr := exec.CommandContext(r.Context(), "git", "-C", d.Project.Path, "rev-parse", "--show-toplevel").Output()
		if gitErr != nil {
			d.Error = "This path is not a local Git working tree."
		} else {
			d.Project.Path = strings.TrimSuffix(string(out), "\n")
			if _, gitErr = exec.CommandContext(r.Context(), "git", "-C", d.Project.Path, "rev-parse", "--verify", "HEAD").Output(); gitErr != nil {
				d.Error = "The repository needs an initial commit."
			} else {
				result, err := w.s.db.Exec("INSERT OR IGNORE INTO projects(name,path) VALUES(?,?)", d.Project.Name, d.Project.Path)
				if err != nil {
					w.fail(rw, err)
					return
				}
				if n, _ := result.RowsAffected(); n == 0 {
					d.Error = "This repository is already registered."
				} else {
					id, _ := result.LastInsertId()
					http.Redirect(rw, r, fmt.Sprintf("/projects/%d", id), 303)
					return
				}
			}
		}
	}
	w.render(rw, 400, d)
}

func (w *Web) newIntent(rw http.ResponseWriter, r *http.Request, csrf string) {
	d, err := w.page("new", csrf)
	if err == nil {
		d.Agents, err = w.s.profiles(false)
	}
	if err != nil {
		w.fail(rw, err)
		return
	}
	d.Intent.ProjectID = idValue(r.URL.Query().Get("project"))
	d.Intent.Budget = 4
	w.render(rw, 200, d)
}

func (w *Web) createIntent(rw http.ResponseWriter, r *http.Request, csrf string) {
	d, err := w.page("new", csrf)
	if err == nil {
		d.Agents, err = w.s.profiles(false)
	}
	if err != nil {
		w.fail(rw, err)
		return
	}
	i := Intent{ProjectID: idValue(r.PostForm.Get("project")), Title: strings.TrimSpace(r.PostForm.Get("title")),
		Goal: strings.TrimSpace(r.PostForm.Get("goal")), Check: strings.TrimSpace(r.PostForm.Get("check"))}
	profileID := idValue(r.PostForm.Get("agent"))
	for _, p := range d.Agents {
		if p.ID == profileID {
			i.Profile, i.Agent = p, p.Runtime
			break
		}
	}
	i.Budget, _ = strconv.Atoi(r.PostForm.Get("budget"))
	d.Intent = i
	valid := false
	for _, p := range d.Projects {
		valid = valid || p.ID == i.ProjectID
	}
	if !valid || i.Title == "" || len(i.Title) > 150 || i.Goal == "" || len(i.Goal) > 20000 || i.Check == "" || len(i.Check) > 3000 ||
		i.Profile.ID == 0 || i.Budget < 1 || i.Budget > 12 {
		d.Error = "Enter a project, title, outcome, acceptance command, agent, and attempt limit from 1 to 12."
		w.render(rw, 400, d)
		return
	}
	if r.PostForm.Get("action") == "queue" {
		err = w.s.pinSkills(&i.Profile)
		if err == nil {
			err = w.s.queueRequirements(i)
		}
		if err != nil {
			d.Error = err.Error()
			w.render(rw, 400, d)
			return
		}
	}
	attachment, err := w.saveImage(r)
	if err != nil {
		d.Error = err.Error()
		w.render(rw, 400, d)
		return
	}
	state := "draft"
	if r.PostForm.Get("action") == "queue" {
		state = "queued"
	}
	result, err := w.s.db.Exec(`INSERT INTO intents(project_id,title,goal,check_cmd,agent,budget,image,status,due,agent_profile)
 VALUES(?,?,?,?,?,?,?,?,?,?)`, i.ProjectID, i.Title, i.Goal, i.Check, i.Agent, i.Budget, attachment, state, time.Now().Unix(), profileSnapshot(i.Profile))
	if err != nil {
		if attachment != "" {
			_ = os.Remove(w.s.imagePath(attachment))
		}
		w.fail(rw, err)
		return
	}
	id, _ := result.LastInsertId()
	http.Redirect(rw, r, fmt.Sprintf("/intents/%d", id), 303)
}

func (w *Web) saveImage(r *http.Request) (string, error) {
	upstream, _, err := r.FormFile("image")
	if errors.Is(err, http.ErrMissingFile) {
		return "", nil
	}
	if err != nil {
		return "", errors.New("Could not read the attachment.")
	}
	defer upstream.Close()
	data, err := io.ReadAll(io.LimitReader(upstream, (8<<20)+1))
	if err != nil || len(data) > 8<<20 {
		return "", errors.New("Image exceeds 8 MB or could not be read.")
	}
	extensions := map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/webp": ".webp", "image/gif": ".gif"}
	ext := extensions[http.DetectContentType(data)]
	if ext == "" {
		return "", errors.New("Choose a PNG, JPEG, WebP, or GIF image.")
	}
	file, err := os.CreateTemp(filepath.Join(w.s.dir, "images"), "attachment-*"+ext)
	if err != nil {
		return "", errors.New("Could not save the attachment.")
	}
	_, writeErr := file.Write(data)
	err = errors.Join(writeErr, file.Close())
	if err != nil {
		_ = os.Remove(file.Name())
		return "", errors.New("Could not save the attachment.")
	}
	return filepath.Base(file.Name()), nil
}

func (w *Web) detail(rw http.ResponseWriter, r *http.Request, csrf string) {
	w.renderIntent(rw, r, csrf, false)
}

func (w *Web) intentPullRequest(rw http.ResponseWriter, r *http.Request, csrf string) {
	w.renderIntent(rw, r, csrf, true)
}

func (w *Web) renderIntent(rw http.ResponseWriter, r *http.Request, csrf string, updatePR bool) {
	d, err := w.page("intent", csrf)
	if err != nil {
		w.fail(rw, err)
		return
	}
	d.Intent, err = w.s.intent(idValue(r.PathValue("id")))
	if err != nil {
		w.fail(rw, err)
		return
	}
	if d.Intent.Status == "queued" && d.Intent.Reason == "" {
		var ready bool
		err = w.s.db.QueryRowContext(r.Context(), `
 SELECT EXISTS (SELECT 1 FROM host_projects p JOIN hosts h ON h.id=p.host_id
 JOIN host_runtimes rt ON rt.host_id=h.id AND rt.kind=?
 WHERE p.project_id=? AND NOT h.revoked AND h.last_seen>? AND rt.enabled AND rt.ready)`,
			d.Intent.Agent, d.Intent.ProjectID, time.Now().Add(-30*time.Second).Unix()).Scan(&ready)
		if err != nil {
			w.fail(rw, err)
			return
		}
		d.WaitingForHost = !ready
	}
	if d.Intent.Status == "draft" && d.Intent.Agent == "" {
		d.Agents, err = w.s.profiles(false)
		if err != nil {
			w.fail(rw, err)
			return
		}
	}
	d.Attempts, err = w.s.attempts(d.Intent.ID)
	if err != nil {
		w.fail(rw, err)
		return
	}
	d.GitHubConfigured = w.github.key != nil
	reviewID := idValue(r.PostForm.Get("attempt"))
	handled := false
	for idx := range d.Attempts {
		a := &d.Attempts[idx]
		if !a.canReview() {
			continue
		}
		if a.PRNumber == 0 {
			a.ReviewTitle = d.Intent.Title
			a.prepareReview(r.Context(), d.Intent, w.s.workPath(d.Intent.ID))
		}
		if updatePR && a.ID == reviewID {
			handled = true
			if err = w.updatePullRequest(r, a); err == nil {
				http.Redirect(rw, r, fmt.Sprintf("/intents/%d#pull-request-%d", d.Intent.ID, a.ID), http.StatusSeeOther)
				return
			}
			a.ReviewError = err.Error()
		}
	}
	if updatePR && !handled {
		w.fail(rw, sql.ErrNoRows)
		return
	}

	if len(d.Attempts) > 0 {
		d.LastOutput, _ = readTail(w.s.logPath(d.Attempts[0].ID), 48<<10)
		if _, statErr := os.Stat(filepath.Join(w.s.workPath(d.Intent.ID), ".git")); statErr == nil {
			d.Worktree = w.s.workPath(d.Intent.ID)
		}
	}
	w.render(rw, 200, d)
}

func (w *Web) control(rw http.ResponseWriter, r *http.Request, _ string) {
	id := idValue(r.PathValue("id"))
	i, err := w.s.intent(id)
	if err != nil {
		w.fail(rw, err)
		return
	}
	var state, reason string
	budget := i.Budget
	switch r.PostForm.Get("action") {
	case "start":
		err := w.queueIntent(r.Context(), i, idValue(r.PostForm.Get("agent")), strings.TrimSpace(r.PostForm.Get("check")))
		if err != nil {
			http.Error(rw, err.Error(), http.StatusConflict)
			return
		}
		http.Redirect(rw, r, fmt.Sprintf("/intents/%d", id), 303)
		return
	case "pause":
		switch i.Status {
		case "queued":
			state = "paused"
		case "running":
			state = "pausing"
		}
	case "cancel":
		switch i.Status {
		case "draft", "queued", "paused", "blocked":
			state = "cancelled"
		case "running", "pausing":
			state = "cancelling"
		}
	case "integrate":
		if err := w.s.retryIntegration(r.Context(), i.ID); err != nil {
			w.fail(rw, err)
			return
		}
	case "recover":
		if i.Status == "interrupted" && r.PostForm.Get("confirmed") == "yes" {
			var pgid int
			if err = w.s.db.QueryRow("SELECT pgid FROM attempts WHERE intent_id=? ORDER BY id DESC LIMIT 1", id).Scan(&pgid); err != nil {
				w.fail(rw, err)
				return
			}
			if processAlive(pgid) {
				http.Error(rw, "The previous process group is still active.", 409)
				return
			}
			state, reason = "paused", "Recovery confirmed. Resume when ready."
		}
	}
	if state == "" {
		http.Redirect(rw, r, fmt.Sprintf("/intents/%d", id), 303)
		return
	}
	profile := ""
	if i.Profile.ID != 0 {
		profile = profileSnapshot(i.Profile)
	}
	result, err := w.s.db.Exec("UPDATE intents SET status=?,reason=?,due=?,budget=?,agent_profile=?,agent=?,check_cmd=? WHERE id=? AND status=?", state, reason, time.Now().Unix(), budget, profile, i.Agent, i.Check, id, i.Status)
	if err != nil {
		w.fail(rw, err)
		return
	}
	if rows, _ := result.RowsAffected(); rows == 0 {
		http.Redirect(rw, r, fmt.Sprintf("/intents/%d", id), 303)
		return
	}
	http.Redirect(rw, r, fmt.Sprintf("/intents/%d", id), 303)
}

func (w *Web) checkpoint(rw http.ResponseWriter, r *http.Request, _ string) {
	id := idValue(r.PathValue("id"))
	text := strings.TrimSpace(r.PostForm.Get("checkpoint"))
	if len(text) > 12000 {
		http.Error(rw, "Checkpoint exceeds 12,000 bytes", 400)
		return
	}
	if _, err := w.s.db.Exec("UPDATE intents SET checkpoint=? WHERE id=? AND status IN ('draft','paused','blocked','interrupted')", text, id); err != nil {
		w.fail(rw, err)
		return
	}
	http.Redirect(rw, r, fmt.Sprintf("/intents/%d", id), 303)
}

func (w *Web) image(rw http.ResponseWriter, r *http.Request, _ string) {
	i, err := w.s.intent(idValue(r.PathValue("id")))
	if err != nil {
		w.fail(rw, err)
		return
	}
	if i.Image == "" {
		http.NotFound(rw, r)
		return
	}
	http.ServeFile(rw, r, w.s.imagePath(i.Image))
}

func (w *Web) logfile(rw http.ResponseWriter, r *http.Request, _ string) {
	id := idValue(r.PathValue("id"))
	rw.Header().Set("Content-Type", "text/plain; charset=utf-8")
	rw.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=garden-run-%d.log", id))
	http.ServeFile(rw, r, w.s.logPath(id))
}

func (w *Web) live(rw http.ResponseWriter, r *http.Request, _ string) {
	id := idValue(r.PathValue("id"))
	i, err := w.s.intent(id)
	if err != nil {
		w.fail(rw, err)
		return
	}
	var attempt int64
	err = w.s.db.QueryRow("SELECT id FROM attempts WHERE intent_id=? ORDER BY id DESC LIMIT 1", id).Scan(&attempt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		w.fail(rw, err)
		return
	}
	output := ""
	if attempt != 0 {
		output, _ = readTail(w.s.logPath(attempt), 48<<10)
	}
	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(struct {
		Status, Output string
		Attempt        int64
	}{i.Status, output, attempt})
}
