package garden

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

type instanceList struct {
	Runtimes []hostRuntime
	Git      *githubTask
}

func (w *Web) instances(rw http.ResponseWriter, r *http.Request, host int64) {
	if err := w.s.expireInstalls(); err != nil {
		w.fail(rw, err)
		return
	}
	_, err := w.s.db.Exec("INSERT OR IGNORE INTO host_runtimes(host_id,kind,name,version) VALUES(?,'codex','codex',''),(?,'opencode','opencode','')", host, host)
	if err != nil {
		w.fail(rw, err)
		return
	}
	rows, err := w.s.db.Query("SELECT id,name,kind FROM host_runtimes WHERE host_id=? ORDER BY id", host)
	if err != nil {
		w.fail(rw, err)
		return
	}
	defer rows.Close()
	var list instanceList
	for rows.Next() {
		var rt hostRuntime
		if err = rows.Scan(&rt.ID, &rt.Name, &rt.Kind); err != nil {
			w.fail(rw, err)
			return
		}
		list.Runtimes = append(list.Runtimes, rt)
	}
	if err = rows.Err(); err != nil {
		w.fail(rw, err)
		return
	}
	list.Git, err = w.s.nextGit(host)
	if err != nil {
		w.fail(rw, err)
		return
	}
	hostJSON(rw, list)
}

func (w *Web) updateInstances(tx *sql.Tx, host int64, report hostReport, reply *hostReply) error {
	now := time.Now().Unix()
	if _, err := tx.Exec("UPDATE hosts SET last_seen=? WHERE id=?", now, host); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, rt := range report.Runtimes {
		if runtimeLabel(rt.Kind) == "" || seen[rt.Kind] {
			return errors.New("invalid runtime")
		}
		seen[rt.Kind] = true
		if report.RuntimeID == 0 {
			if _, err := tx.Exec("INSERT OR IGNORE INTO host_runtimes(host_id,kind,name,version) VALUES(?,?,?,'')", host, rt.Kind, rt.Kind); err != nil {
				return err
			}
		}
		var api, login bool
		err := tx.QueryRow(`SELECT id,login_requested,COALESCE(NULLIF(auth_mode,'runtime'),(SELECT auth_mode FROM ai_runtimes WHERE kind='codex'),'chatgpt')='api'
 FROM host_runtimes WHERE host_id=? AND kind=? AND (id=? OR (?=0 AND name=kind))`, host, rt.Kind, report.RuntimeID, report.RuntimeID).Scan(&rt.ID, &login, &api)
		if err != nil {
			return err
		}
		if rt.Kind == "codex" {
			var legacy bool
			if err = tx.QueryRow("SELECT login_requested FROM hosts WHERE id=?", host).Scan(&legacy); err != nil {
				return err
			}
			reply.Login = login || legacy
			l := report.Login
			if _, err = tx.Exec("UPDATE host_runtimes SET login_requested=0,login_status=?,login_url=?,login_code=? WHERE id=?", l.Status, l.URL, l.Code, rt.ID); err != nil {
				return err
			}
			if _, err = tx.Exec("UPDATE hosts SET login_requested=0,login_status=?,login_url=?,login_code=? WHERE id=? AND EXISTS(SELECT 1 FROM host_runtimes WHERE id=? AND name=kind)", l.Status, l.URL, l.Code, host, rt.ID); err != nil {
				return err
			}
			if api && rt.Version != "" {
				_, e := w.s.credential("codex", "openai")
				rt.Ready = e == nil
			}
			if err = updateHostCodexAccount(tx, rt.ID, report, reply); err != nil {
				return err
			}
		}
		models := []string{}
		if rt.Kind == "codex" && rt.Ready {
			for _, model := range rt.Models {
				if modelID.MatchString(model) {
					models = append(models, model)
				}
			}
		}
		encoded, _ := json.Marshal(models)
		_, err = tx.Exec("UPDATE host_runtimes SET version=?,ready=?,models=? WHERE id=?", rt.Version, rt.Ready, string(encoded), rt.ID)
		if err != nil {
			return err
		}
		if report.Active == 0 && report.RuntimeID != 0 && !reply.Login && reply.Reset == nil {
			err = tx.QueryRow(`UPDATE host_runtimes SET install_requested=0,setup_status='Installing',lease=?,deadline=?
 WHERE id=? AND install_requested AND deadline>? AND NOT EXISTS(SELECT 1 FROM attempts WHERE runtime_id=? AND status='running') RETURNING operation,kind`, now+30, now+300, rt.ID, now, rt.ID).Scan(&reply.Operation, &reply.Install)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
	}
	return nil
}

func (s *Store) requestInstall(host, id int64, cancel bool) error {
	if cancel {
		_, err := s.db.Exec("UPDATE host_runtimes SET operation='',install_requested=0,setup_status='Cancelled' WHERE host_id=? AND id=? AND operation<>''", host, id)
		return err
	}
	_, err := s.db.Exec(`UPDATE host_runtimes SET operation=hex(randomblob(16)),install_requested=1,setup_status='Pending',deadline=?,lease=0,retries=0
 WHERE host_id=? AND id=? AND operation=''`, time.Now().Unix()+300, host, id)
	return err
}

func (s *Store) expireInstalls() error {
	now := time.Now().Unix()
	_, err := s.db.Exec(`UPDATE host_runtimes SET operation='',install_requested=0,setup_status='Timed out'
 WHERE operation<>'' AND (deadline<=? OR (lease>0 AND lease<=?))`, now, now)
	return err
}

type installReport struct {
	ID                int64
	Operation, Status string
	Transient         bool
}

func (w *Web) installProgress(rw http.ResponseWriter, r *http.Request, host int64) {
	var p installReport
	if !decodeHost(rw, r, &p, 4096) {
		return
	}
	now := time.Now().Unix()
	tx, err := w.s.db.Begin()
	if err != nil {
		w.fail(rw, err)
		return
	}
	defer tx.Rollback()
	var retries int
	err = tx.QueryRow(`UPDATE host_runtimes SET lease=? WHERE id=? AND host_id=? AND operation=? AND operation<>'' AND lease>? AND deadline>? RETURNING retries`, now+30, p.ID, host, p.Operation, now, now).Scan(&retries)
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(rw, "Installation expired or cancelled", 409)
		return
	}
	if err == nil {
		_, err = tx.Exec("UPDATE hosts SET last_seen=? WHERE id=?", now, host)
	}
	if err == nil && p.Status != "" {
		if p.Transient && retries < 3 {
			_, err = tx.Exec("UPDATE host_runtimes SET operation=hex(randomblob(16)),lease=0,retries=retries+1,deadline=?,install_requested=1,setup_status='Pending' WHERE id=?", now+300, p.ID)
		} else {
			_, err = tx.Exec("UPDATE host_runtimes SET operation='',setup_status=?,ready=0 WHERE id=?", clip(p.Status, 400), p.ID)
		}
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		w.fail(rw, err)
		return
	}
	rw.WriteHeader(204)
}
