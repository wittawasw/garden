package garden

import (
	"database/sql"
	"errors"
	"net/http"
)

type assistantTurn struct{ Question, Answer, Failure, DraftTitle, DraftURL string }

func (s *Store) chatTurns(id int64, recent bool) ([]assistantTurn, error) {
	query := "SELECT question,answer,failure,draft_title,draft_url FROM assistant_turns WHERE assistant_chat_id=? ORDER BY id"
	if recent {
		query = "SELECT question,answer,failure,draft_title,draft_url FROM (SELECT * FROM assistant_turns WHERE assistant_chat_id=? AND failure='' ORDER BY id DESC LIMIT 6) ORDER BY id"
	}
	rows, err := s.db.Query(query, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var turns []assistantTurn
	for rows.Next() {
		var turn assistantTurn
		if err := rows.Scan(&turn.Question, &turn.Answer, &turn.Failure, &turn.DraftTitle, &turn.DraftURL); err != nil {
			return nil, err
		}
		turns = append(turns, turn)
	}
	return turns, rows.Err()
}

func (w *Web) beginChatTurn(r *http.Request, question string) (chatID, turnID int64, release func(), err error) {
	raw := r.PostForm.Get("chat")
	chatID = idValue(raw)
	tx, err := w.s.db.BeginTx(r.Context(), nil)
	if err != nil {
		return
	}
	defer tx.Rollback()
	if raw == "" {
		var res sql.Result
		res, err = tx.Exec("INSERT INTO assistant_chats(title) VALUES(substr(?,1,80))", question)
		if err != nil {
			return
		}
		chatID, err = res.LastInsertId()
	} else {
		err = tx.QueryRow("SELECT id FROM assistant_chats WHERE id=?", chatID).Scan(&chatID)
	}
	if err != nil {
		return
	}
	if _, busy := w.activeChats.LoadOrStore(chatID, true); busy {
		err = errChatBusy
		return
	}
	release = func() { w.activeChats.Delete(chatID) }
	var res sql.Result
	res, err = tx.Exec("INSERT INTO assistant_turns(assistant_chat_id,question) VALUES(?,?)", chatID, question)
	if err == nil {
		turnID, err = res.LastInsertId()
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		release()
	}
	return
}

var errChatBusy = errors.New("A reply is already in progress.")
