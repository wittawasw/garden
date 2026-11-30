package garden

import (
	"net/http"
	"strings"
)

type Runtime struct {
	Name, Executable string
}

func (s *Store) runtimes() ([]Runtime, error) {
	rows, err := s.db.Query("SELECT name, executable FROM runtimes ORDER BY name, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var runtimes []Runtime
	for rows.Next() {
		var runtime Runtime
		if err := rows.Scan(&runtime.Name, &runtime.Executable); err != nil {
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
	err = w.s.db.QueryRowContext(r.Context(), `
 SELECT COUNT(*), COUNT(DISTINCT attempts.intent_id)
 FROM attempts JOIN intents ON intents.id = attempts.intent_id
 WHERE intents.agent = 'codex'`).Scan(&data.CodexAttempts, &data.CodexIntents)
	if err != nil {
		w.fail(rw, err)
		return
	}
	w.render(rw, http.StatusOK, data)
}

func (w *Web) newRuntime(rw http.ResponseWriter, _ *http.Request, csrf string) {
	data, err := w.page("new-runtime", csrf)
	if err != nil {
		w.fail(rw, err)
		return
	}
	w.render(rw, http.StatusOK, data)
}

func (w *Web) createRuntime(rw http.ResponseWriter, r *http.Request, csrf string) {
	data, err := w.page("new-runtime", csrf)
	if err != nil {
		w.fail(rw, err)
		return
	}
	data.CustomRuntime = Runtime{
		Name:       strings.TrimSpace(r.PostForm.Get("name")),
		Executable: strings.TrimSpace(r.PostForm.Get("executable")),
	}
	if data.CustomRuntime.Name == "" || len(data.CustomRuntime.Name) > 120 || data.CustomRuntime.Executable == "" || strings.ContainsRune(data.CustomRuntime.Executable, 0) {
		data.Error = "Enter a runtime name of up to 120 bytes and an executable."
		w.render(rw, http.StatusBadRequest, data)
		return
	}
	if _, err := w.s.db.Exec("INSERT INTO runtimes(name, executable) VALUES (?, ?)", data.CustomRuntime.Name, data.CustomRuntime.Executable); err != nil {
		w.fail(rw, err)
		return
	}
	http.Redirect(rw, r, "/runtimes", http.StatusSeeOther)
}
