package garden

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func (s *Store) runtimeHostNames(ctx context.Context) (map[string][]string, error) {
	rows, err := s.db.QueryContext(ctx, `
 SELECT DISTINCT rt.kind,h.name
 FROM host_runtimes rt JOIN hosts h ON h.id=rt.host_id
 WHERE rt.enabled AND NOT h.revoked
 ORDER BY rt.kind,h.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	hosts := make(map[string][]string)
	for rows.Next() {
		var kind, name string
		if err := rows.Scan(&kind, &name); err != nil {
			return nil, err
		}
		hosts[kind] = append(hosts[kind], name)
	}
	return hosts, rows.Err()
}

type Runtime struct {
	ID               string
	Name, Executable string
}

func (s *Store) runtimes() ([]Runtime, error) {
	rows, err := s.db.Query("SELECT id, name, executable FROM runtimes ORDER BY name, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var runtimes []Runtime
	for rows.Next() {
		var runtime Runtime
		if err := rows.Scan(&runtime.ID, &runtime.Name, &runtime.Executable); err != nil {
			return nil, err
		}
		runtimes = append(runtimes, runtime)
	}
	return runtimes, rows.Err()
}

func (w *Web) runtimes(rw http.ResponseWriter, r *http.Request, csrf string) {
	data, err := w.page("runtimes", csrf)
	if err != nil {
		w.fail(rw, err)
		return
	}
	registered, err := w.s.runtimes()
	if err != nil {
		w.fail(rw, err)
		return
	}
	data.RegisteredRuntimes = registered
	data.Runtimes, err = w.runtimeViews()
	if err != nil {
		w.fail(rw, err)
		return
	}
	data.HostedRuntimes, err = w.s.hostRuntimeRows()
	if err != nil {
		w.fail(rw, err)
		return
	}
	err = w.s.db.QueryRowContext(r.Context(), `
 SELECT COUNT(*), COUNT(DISTINCT attempts.intent_id)
 FROM attempts JOIN intents ON intents.id = attempts.intent_id
 WHERE intents.agent = 'codex'`).Scan(&data.CodexAttempts, &data.CodexIntents)
	if err != nil {
		w.fail(rw, err)
		return
	}
	data.ShowCodexUsage = data.CodexAttempts > 0 || data.CodexHold != nil
	for _, runtime := range data.Runtimes {
		if runtime.Kind == "codex" && runtime.Registered {
			data.ShowCodexUsage = true
		}
	}
	w.render(rw, http.StatusOK, data)
}

func (s *Store) hostRuntimeRows() ([]resourceRow, error) {
	rows, err := s.db.Query(`
 SELECT h.id,h.name,h.last_seen>?,rt.kind,rt.version,rt.ready,rt.id,rt.name
 FROM host_runtimes rt JOIN hosts h ON h.id=rt.host_id
 WHERE rt.enabled AND NOT h.revoked
 ORDER BY h.name,h.id,rt.kind`, time.Now().Add(-30*time.Second).Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var runtimes []resourceRow
	for rows.Next() {
		var id, rid int64
		var host, kind, version, name string
		var online, ready bool
		if err := rows.Scan(&id, &host, &online, &kind, &version, &ready, &rid, &name); err != nil {
			return nil, err
		}
		details := host
		if version != "" {
			details += " · " + version
		}
		status := "Ready"
		switch {
		case !online:
			status = "Offline"
		case version == "":
			status = "Not installed"
		case !ready:
			status = "Unavailable"
		}
		url := "/hosts/" + strconv.FormatInt(id, 10) + "#runtime-" + kind
		label := runtimeLabel(kind)
		if name != kind {
			label = name + " · " + label
			url = "/hosts/" + strconv.FormatInt(id, 10) + "#runtime-" + strconv.FormatInt(rid, 10)
		}
		runtimes = append(runtimes, resourceRow{label, url, details, status})
	}
	return runtimes, rows.Err()
}

func (w *Web) newRuntime(rw http.ResponseWriter, r *http.Request, csrf string) {
	data, err := w.page("new-runtime", csrf)
	if err != nil {
		w.fail(rw, err)
		return
	}
	runtimes, err := w.runtimeViews()
	if err != nil {
		w.fail(rw, err)
		return
	}
	kind := r.URL.Query().Get("kind")
	for _, runtime := range runtimes {
		if runtime.Kind == kind {
			destination := "/agents/runtimes/" + kind
			if runtime.Registered {
				destination = "/runtimes/" + kind
			}
			http.Redirect(rw, r, destination, http.StatusSeeOther)
			return
		}
		if !runtime.Registered {
			data.Runtimes = append(data.Runtimes, runtime)
		}
	}
	status := http.StatusOK
	if kind != "" {
		data.Error = "Choose a runtime type."
		status = http.StatusBadRequest
	}
	w.render(rw, status, data)
}

func (w *Web) runtimeDetail(rw http.ResponseWriter, r *http.Request, csrf string) {
	data, err := w.page("runtime-detail", csrf)
	if err == nil {
		data.Runtime, err = w.runtimeView(r.PathValue("kind"))
	}
	if err != nil {
		w.fail(rw, err)
		return
	}
	w.render(rw, http.StatusOK, data)
}

func (w *Web) customRuntimeData(r *http.Request, page, csrf string) (viewData, error) {
	data, err := w.page(page, csrf)
	if err == nil && r.PathValue("id") != "" {
		id := r.PathValue("id")
		err = w.s.db.QueryRow("SELECT id, name, executable FROM runtimes WHERE id=? OR legacy_id=?", id, id).
			Scan(&data.CustomRuntime.ID, &data.CustomRuntime.Name, &data.CustomRuntime.Executable)
	}
	return data, err
}

func (w *Web) customRuntimePage(rw http.ResponseWriter, r *http.Request, csrf string) {
	page := "custom-runtime"
	if strings.HasSuffix(r.URL.Path, "/edit") {
		page = "edit-runtime"
	}
	data, err := w.customRuntimeData(r, page, csrf)
	if err != nil {
		w.fail(rw, err)
		return
	}
	w.render(rw, http.StatusOK, data)
}

func (w *Web) createRuntime(rw http.ResponseWriter, r *http.Request, csrf string) {
	page := "new-custom-runtime"
	if r.PathValue("id") != "" {
		page = "edit-runtime"
	}
	data, err := w.customRuntimeData(r, page, csrf)
	if err != nil {
		w.fail(rw, err)
		return
	}
	runtime := &data.CustomRuntime
	runtime.Name = strings.TrimSpace(r.PostForm.Get("name"))
	runtime.Executable = strings.TrimSpace(r.PostForm.Get("executable"))
	if runtime.Name == "" || len(runtime.Name) > 120 || runtime.Executable == "" || strings.ContainsRune(runtime.Executable, 0) {
		data.Error = "Enter a runtime name of up to 120 bytes and an executable."
		w.render(rw, http.StatusBadRequest, data)
		return
	}
	destination := "/runtimes"
	if runtime.ID == "" {
		runtime.ID, err = newResourceID()
		if err == nil {
			_, err = w.s.db.Exec("INSERT INTO runtimes(id, name, executable) VALUES (?, ?, ?)", runtime.ID, runtime.Name, runtime.Executable)
		}
	} else {
		_, err = w.s.db.Exec("UPDATE runtimes SET name=?, executable=? WHERE id=?", runtime.Name, runtime.Executable, runtime.ID)
		destination = customRuntimeURL(runtime.ID)
	}
	if err != nil {
		w.fail(rw, err)
		return
	}
	http.Redirect(rw, r, destination, http.StatusSeeOther)
}
