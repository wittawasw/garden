package garden

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

var hostInstallOrigin = regexp.MustCompile(`^https?://[a-zA-Z0-9.:\[\]-]+$`)

type hostRuntime struct {
	ID, Active                                        int64
	Name, LoginStatus, LoginURL, LoginCode, Operation string
	Kind, Version, SetupStatus, AuthMode              string
	Ready, Enabled                                    bool
	Models                                            []string `json:",omitempty"`
}
type hostProject struct {
	ID                                                                int64
	Name, Repository, Setup, GithubRepo, Target, PublicKey, GitStatus string
}
type hostView struct {
	ID                                               int64
	Name, Platform, LoginStatus, LoginURL, LoginCode string
	Active                                           int64
	Online, Revoked                                  bool
	Runtimes                                         []hostRuntime
	Projects                                         []hostProject
}
type hostReport struct {
	RuntimeID  int64
	Quota      *codexQuotaResponse
	Redemption *hostCodexRedemption
	Output     string
	Runtimes   []hostRuntime
	Login      codexLoginAttempt
	Active     int64
}
type hostReply struct {
	Operation   string
	Reset       *hostCodexReset
	Git         *githubTask
	Login, Stop bool
	Install     string
	Job         *hostJob
}
type enrollment struct{ Name, Platform, Identity string }

func hostToken() (string, error) {
	var raw [32]byte
	_, err := rand.Read(raw[:])
	return hex.EncodeToString(raw[:]), err
}
func (s *Store) issuePairing() (string, error) {
	token, err := hostToken()
	if err != nil {
		return "", err
	}
	now := time.Now()
	if _, err = s.db.Exec("DELETE FROM host_pairings WHERE expires<=?", now.Unix()); err != nil {
		return "", err
	}
	_, err = s.db.Exec("INSERT INTO host_pairings(digest,expires) VALUES(?,?)", hashToken(token), now.Add(10*time.Minute).Unix())
	return token, err
}
func (w *Web) registerHosts(m *http.ServeMux) {
	m.HandleFunc("GET /install.sh", func(rw http.ResponseWriter, r *http.Request) {
		origin := hostOrigin(r)
		if !hostInstallOrigin.MatchString(origin) {
			http.Error(rw, "Invalid Garden address", 400)
			return
		}
		script, err := assets.ReadFile("static/install-host.sh")
		if err != nil {
			w.fail(rw, err)
			return
		}
		rw.Header().Set("Content-Type", "text/plain; charset=utf-8")
		rw.Header().Set("Cache-Control", "no-store")
		_, _ = rw.Write([]byte(strings.Replace(string(script), "__GARDEN_URL__", origin, 1)))
	})
	m.HandleFunc("GET /hosts/{id}/codex-login", w.auth(w.hostLoginPage))
	m.HandleFunc("GET /host-downloads/{binary}", func(rw http.ResponseWriter, r *http.Request) {
		name := r.PathValue("binary")
		for _, osName := range []string{"linux", "darwin"} {
			for _, arch := range []string{"arm64", "amd64"} {
				if name == "garden-host-"+osName+"-"+arch {
					path := filepath.Join("bin", "downloads", name)
					if _, err := os.Stat(path); err != nil && osName == runtime.GOOS && arch == runtime.GOARCH {
						path = "bin/garden-host"
					}
					http.ServeFile(rw, r, path)
					return
				}
			}
		}
		http.NotFound(rw, r)
	})
	m.HandleFunc("GET /hosts", w.auth(w.hostsPage))
	m.HandleFunc("GET /hosts/{id}", w.auth(w.hostsPage))
	m.HandleFunc("POST /hosts", w.auth(w.hostsPage))
	m.HandleFunc("POST /host-api/git-result", w.hostAuth(w.gitResult))
	m.HandleFunc("POST /projects/{id}/github", w.auth(w.projectGithub))
	m.HandleFunc("POST /host-api/enroll", w.enrollHost)
	m.HandleFunc("POST /host-api/instances", w.hostAuth(w.instances))
	m.HandleFunc("POST /host-api/install", w.hostAuth(w.installProgress))
	m.HandleFunc("POST /host-api/poll", w.hostAuth(w.pollHost))
	m.HandleFunc("POST /host-api/result", w.hostAuth(w.hostResult))
}
func decodeHost(rw http.ResponseWriter, r *http.Request, v any, limit int64) bool {
	r.Body = http.MaxBytesReader(rw, r.Body, limit)
	if json.NewDecoder(r.Body).Decode(v) != nil {
		http.Error(rw, "Invalid host message", 400)
		return false
	}
	return true
}
func hostJSON(rw http.ResponseWriter, v any) {
	rw.Header().Set("Content-Type", "application/json")
	rw.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(rw).Encode(v)
}
func (w *Web) enrollHost(rw http.ResponseWriter, r *http.Request) {
	var e enrollment
	if !decodeHost(rw, r, &e, 4096) {
		return
	}
	key, err := hex.DecodeString(e.Identity)
	if err != nil || len(key) != 32 || len(e.Name) > 255 || e.Name == "" || len(e.Platform) > 100 {
		http.Error(rw, "Invalid host identity", 400)
		return
	}
	tx, err := w.s.db.Begin()
	if err != nil {
		w.fail(rw, err)
		return
	}
	defer tx.Rollback()
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	res, err := tx.Exec("DELETE FROM host_pairings WHERE digest=? AND expires>?", hashToken(token), time.Now().Unix())
	if err != nil {
		w.fail(rw, err)
		return
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		http.Error(rw, "Invalid or expired pairing token", 401)
		return
	}
	_, err = tx.Exec("INSERT INTO hosts(name,platform,identity) VALUES(?,?,?)", e.Name, e.Platform, hashToken(e.Identity))
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		w.fail(rw, err)
		return
	}
	rw.WriteHeader(204)
}
func (w *Web) hostAuth(next func(http.ResponseWriter, *http.Request, int64)) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		key, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		var id int64
		if !ok {
			http.Error(rw, "Host authorization rejected", http.StatusUnauthorized)
			return
		}
		err := w.s.db.QueryRow("SELECT id FROM hosts WHERE identity=? AND revoked=0", hashToken(key)).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(rw, "Host authorization rejected", 401)
			return
		}
		if err != nil {
			w.fail(rw, err)
			return
		}
		next(rw, r, id)
	}
}
func (s *Store) listHosts() ([]hostView, error) {
	if err := s.expireInstalls(); err != nil {
		return nil, err
	}
	rows, err := s.db.Query("SELECT id,name,platform,last_seen>?,revoked,login_status,login_url,login_code,COALESCE((SELECT id FROM attempts WHERE host_id=hosts.id AND status='running' LIMIT 1),0) FROM hosts ORDER BY id", time.Now().Add(-30*time.Second).Unix())
	if err != nil {
		return nil, err
	}
	var list []hostView
	for rows.Next() {
		var h hostView
		if err = rows.Scan(&h.ID, &h.Name, &h.Platform, &h.Online, &h.Revoked, &h.LoginStatus, &h.LoginURL, &h.LoginCode, &h.Active); err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, h)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for i := range list {
		h := &list[i]
		rows, err = s.db.Query("SELECT id,name,login_status,login_url,login_code,operation,COALESCE((SELECT id FROM attempts WHERE runtime_id=r.id AND status='running'),0),kind,version,ready,enabled,setup_status,auth_mode FROM host_runtimes r WHERE host_id=? ORDER BY kind,id", h.ID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var rt hostRuntime
			if err = rows.Scan(&rt.ID, &rt.Name, &rt.LoginStatus, &rt.LoginURL, &rt.LoginCode, &rt.Operation, &rt.Active, &rt.Kind, &rt.Version, &rt.Ready, &rt.Enabled, &rt.SetupStatus, &rt.AuthMode); err != nil {
				rows.Close()
				return nil, err
			}
			h.Runtimes = append(h.Runtimes, rt)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		rows, err = s.db.Query("SELECT p.id,p.name,hp.repository,hp.setup_command,p.github_repo,p.target_branch FROM host_projects hp JOIN projects p ON p.id=hp.project_id WHERE hp.host_id=?", h.ID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var p hostProject
			if err = rows.Scan(&p.ID, &p.Name, &p.Repository, &p.Setup, &p.GithubRepo, &p.Target); err != nil {
				rows.Close()
				return nil, err
			}
			h.Projects = append(h.Projects, p)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		for idx := range h.Projects {
			if err = s.githubAccess(context.Background(), h.ID, &h.Projects[idx]); err != nil {
				return nil, err
			}
		}
	}
	return list, nil
}
func (w *Web) hostsPage(rw http.ResponseWriter, r *http.Request, csrf string) {
	d, err := w.page("hosts", csrf)
	if err != nil {
		w.fail(rw, err)
		return
	}
	if r.Method == "POST" {
		id := idValue(r.FormValue("host"))
		kind := r.FormValue("kind")
		rid := idValue(r.FormValue("runtime"))
		if rid == 0 && kind != "" && r.FormValue("action") != "add-runtime" {
			_ = w.s.db.QueryRow("SELECT id FROM host_runtimes WHERE host_id=? AND name=?", id, kind).Scan(&rid)
		}
		project := idValue(r.FormValue("project"))
		switch r.FormValue("action") {
		case "git-key", "git-verify":
			err = w.s.requestGit(id, project, strings.TrimPrefix(r.FormValue("action"), "git-"))
		case "git-retry":
			_, err = w.s.db.Exec("UPDATE host_git_tasks SET state='queued',detail='' WHERE attempt_id=? AND state='failed' AND operation IN ('commit','push')", idValue(r.FormValue("attempt")))
		case "pair":
			d.Pairing, err = w.s.issuePairing()
			d.Notice = hostOrigin(r)
		case "toggle":
			err = w.s.toggleInstance(id, kind, rid)
		case "add-runtime":
			name := strings.TrimSpace(r.FormValue("name"))
			if name == "" || len(name) > 80 || runtimeLabel(kind) == "" || runtimeLabel(name) != "" {
				http.Error(rw, "Choose a unique runtime name and type", 400)
				return
			}
			res, e := w.s.db.Exec("INSERT OR IGNORE INTO host_runtimes(host_id,kind,name,version) VALUES(?,?,?,'')", id, kind, name)
			if e != nil {
				w.fail(rw, e)
				return
			}
			if n, _ := res.RowsAffected(); n == 0 {
				http.Error(rw, "Runtime name already exists", 409)
				return
			}
		case "install", "cancel-install":
			err = w.s.requestInstall(id, rid, r.FormValue("action") == "cancel-install")
		case "mode":
			mode := r.FormValue("mode")
			if mode != "chatgpt" && mode != "api" && mode != "runtime" {
				http.Error(rw, "Invalid authentication mode", 400)
				return
			}
			_, err = w.s.db.Exec("UPDATE host_runtimes SET auth_mode=?,ready=0 WHERE host_id=? AND kind='codex' AND id=?", mode, id, rid)
		case "interrupt":
			w.hostFinish.Lock()
			err = w.s.interruptHostAttempt(id, idValue(r.FormValue("attempt")))
			w.hostFinish.Unlock()
		case "login":
			_, err = w.s.db.Exec("UPDATE host_runtimes SET login_requested=1,login_status='Waiting for host',login_url='',login_code='' WHERE host_id=? AND id=? AND kind='codex'", id, rid)
		case "revoke":
			_, err = w.s.db.Exec("UPDATE hosts SET revoked=1,login_url='',login_code='' WHERE id=?", id)
		case "assign":
			repo := strings.TrimSpace(r.FormValue("repository"))
			if repo == "" || strings.HasPrefix(repo, "-") || strings.Contains(repo, "::") {
				http.Error(rw, "Enter a repository path or Git SSH URL", 400)
				return
			}
			setup := strings.TrimSpace(r.FormValue("setup"))
			if len(setup) > 3000 {
				http.Error(rw, "Setup command exceeds 3000 bytes", 400)
				return
			}
			_, err = w.s.db.Exec("INSERT INTO host_projects(host_id,project_id,repository,setup_command) VALUES(?,?,?,?) ON CONFLICT(host_id,project_id) DO UPDATE SET repository=excluded.repository,setup_command=excluded.setup_command", id, project, repo, setup)
		case "unassign":
			_, err = w.s.db.Exec("DELETE FROM host_projects WHERE host_id=? AND project_id=?", id, project)
		default:
			http.Error(rw, "Unknown action", 400)
			return
		}
		if err != nil {
			w.fail(rw, err)
			return
		}
		if r.FormValue("action") == "login" {
			http.Redirect(rw, r, fmt.Sprintf("/hosts/%d/codex-login?runtime=%d", id, rid), 303)
			return
		}
		if d.Pairing == "" {
			destination := "/hosts"
			if id != 0 {
				destination = fmt.Sprintf("/hosts/%d", id)
			}
			http.Redirect(rw, r, destination, 303)
			return
		}
	}
	d.Hosts, err = w.s.listHosts()
	if err != nil {
		w.fail(rw, err)
		return
	}
	if raw := r.PathValue("id"); raw != "" {
		for _, host := range d.Hosts {
			if host.ID == idValue(raw) {
				d.Host = host
				break
			}
		}
		if d.Host.ID == 0 {
			w.fail(rw, sql.ErrNoRows)
			return
		}
	}
	w.render(rw, 200, d)
}
func (w *Web) pollHost(rw http.ResponseWriter, r *http.Request, id int64) {
	var report hostReport
	if !decodeHost(rw, r, &report, 256<<10) {
		return
	}
	if (report.RuntimeID == 0 && len(report.Runtimes) != 2) || (report.RuntimeID != 0 && len(report.Runtimes) != 1) {
		http.Error(rw, "Invalid runtime report", 400)
		return
	}
	u, _ := url.Parse(report.Login.URL)
	if report.Login.URL != "" && (u == nil || u.Scheme != "https" || u.User != nil || (u.Host != "auth.openai.com" && u.Host != "chatgpt.com")) {
		http.Error(rw, "Invalid login URL", 400)
		return
	}
	tx, err := w.s.db.Begin()
	if err != nil {
		w.fail(rw, err)
		return
	}
	defer tx.Rollback()
	reply := hostReply{}
	err = w.updateInstances(tx, id, report, &reply)
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		w.fail(rw, err)
		return
	}
	if report.Active != 0 {
		var status string
		err = w.s.db.QueryRow("SELECT i.status FROM attempts a JOIN intents i ON i.id=a.intent_id WHERE a.id=? AND a.host_id=? AND a.status='running' AND (?=0 OR a.runtime_id=?)", report.Active, id, report.RuntimeID, report.RuntimeID).Scan(&status)
		reply.Stop = err != nil || status != "running"
		if !reply.Stop && report.Output != "" {
			if err = os.WriteFile(w.s.logPath(report.Active), []byte(report.Output), 0600); err != nil {
				w.fail(rw, err)
				return
			}
		}
	} else if !reply.Login && reply.Install == "" && reply.Reset == nil {
		if report.RuntimeID == 0 {
			reply.Git, err = w.s.nextGit(id)
		}
		if err != nil {
			w.fail(rw, err)
			return
		}
		if reply.Git != nil {
			hostJSON(rw, reply)
			return
		}
		// A client that restarted cannot still own its old subprocess or resume it automatically.
		var outstanding int64
		err = w.s.db.QueryRow("SELECT id FROM attempts WHERE host_id=? AND status='running' AND (?=0 OR runtime_id=?)", id, report.RuntimeID, report.RuntimeID).Scan(&outstanding)
		if err == nil {
			http.Error(rw, fmt.Sprintf("Unresolved host attempt %d; use Interrupt attempt on the Hosts page after inspecting its checkout", outstanding), 409)
			return
		}
		if !errors.Is(err, sql.ErrNoRows) {
			w.fail(rw, err)
			return
		}
		i, p, a, err := w.s.claimRuntime(id, report.RuntimeID)
		if err == nil {
			reply.Job, err = w.s.prepareHostJob(r.Context(), id, i, p, a)
			if err != nil {
				a.Status = "blocked"
				if finishErr := w.s.finish(a, "blocked", err.Error(), "", 0, nil); finishErr != nil {
					w.fail(rw, finishErr)
					return
				}
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			w.fail(rw, err)
			return
		}
	}
	hostJSON(rw, reply)
}

func hostOrigin(r *http.Request) string {
	scheme := "https"
	if h, _, err := net.SplitHostPort(r.Host); err == nil && (h == "localhost" || net.ParseIP(h).IsLoopback()) && r.TLS == nil {
		scheme = "http"
	}
	return scheme + "://" + r.Host
}
func (s *Store) toggleHostRuntime(id int64, kind string) error {
	return s.toggleInstance(id, kind, 0)
}
func (s *Store) toggleInstance(id int64, kind string, rid int64) error {
	if runtimeLabel(kind) == "" {
		return errors.New("invalid runtime")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var enabled bool
	err = tx.QueryRow("UPDATE host_runtimes SET enabled=NOT enabled WHERE host_id=? AND kind=? AND ((?=0 AND name=kind) OR id=?) RETURNING enabled", id, kind, rid, rid).Scan(&enabled)
	if err != nil {
		return err
	}
	if enabled {
		mode := "chatgpt"
		if kind == "opencode" {
			mode = "provider"
		}
		_, err = tx.Exec("INSERT OR IGNORE INTO ai_runtimes(kind,binary,auth_mode,config) VALUES(?,?,?,'{}')", kind, kind, mode)
		if err != nil {
			return err
		}
		_, err = tx.Exec("INSERT INTO ai_agents(runtime,name,model,prompt,skills,managed_skills) SELECT ?,?,'','','','' WHERE NOT EXISTS(SELECT 1 FROM ai_agents WHERE runtime=? AND archived=0)", kind, runtimeLabel(kind), kind)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) interruptHostAttempt(host, attempt int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var intent int64
	err = tx.QueryRow("UPDATE attempts SET status='interrupted',finished=? WHERE id=? AND host_id=? AND status='running' RETURNING intent_id", time.Now().Unix(), attempt, host).Scan(&intent)
	if err != nil {
		return err
	}
	_, err = tx.Exec("UPDATE intents SET status='interrupted',reason='Host attempt interrupted. Confirm its processes have stopped before resuming.' WHERE id=?", intent)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (w *Web) hostLoginPage(rw http.ResponseWriter, r *http.Request, csrf string) {
	d, err := w.page("host-login", csrf)
	if err == nil {
		err = w.s.db.QueryRow("SELECT login_status,login_url,login_code FROM host_runtimes WHERE host_id=? AND EXISTS(SELECT 1 FROM hosts WHERE id=host_runtimes.host_id AND revoked=0) AND kind='codex' AND id=COALESCE(NULLIF(?,0), (SELECT id FROM host_runtimes WHERE host_id=? AND name='codex'))", idValue(r.PathValue("id")), idValue(r.URL.Query().Get("runtime")), idValue(r.PathValue("id"))).Scan(&d.Login.Status, &d.Login.URL, &d.Login.Code)
	}
	if err != nil {
		w.fail(rw, err)
		return
	}
	d.Login.Pending = d.Login.URL != "" || d.Login.Status == "" || d.Login.Status == "Waiting for host" || strings.HasPrefix(d.Login.Status, "Starting")
	w.render(rw, 200, d)
}
