package garden

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

type hostCodexReset struct {
	CreditID, Key string
}

type hostCodexRedemption struct {
	Key, Outcome string
}

func updateHostCodexAccount(tx *sql.Tx, host int64, report hostReport, reply *hostReply) error {
	quota := ""
	if report.Quota != nil {
		raw, err := json.Marshal(report.Quota)
		if err != nil {
			return err
		}
		quota = string(raw)
	}
	if _, err := tx.Exec(`
 INSERT INTO host_codex_accounts(runtime_id,quota) VALUES(?,?)
 ON CONFLICT(runtime_id) DO UPDATE SET quota=excluded.quota`, host, quota); err != nil {
		return err
	}
	if result := report.Redemption; result != nil && codexResetNotices[result.Outcome] != "" {
		if _, err := tx.Exec("UPDATE host_codex_accounts SET outcome=? WHERE runtime_id=? AND request_key=? AND outcome=''", result.Outcome, host, result.Key); err != nil {
			return err
		}
	}
	if report.Active != 0 || reply.Login || report.Quota == nil {
		return nil
	}
	var reset hostCodexReset
	err := tx.QueryRow("SELECT credit_id,request_key FROM host_codex_accounts WHERE runtime_id=? AND request_key<>'' AND outcome=''", host).Scan(&reset.CreditID, &reset.Key)
	if err == nil {
		reply.Reset = &reset
	} else if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return err
}

func redeemHostCodexReset(parent context.Context, launch runtimeLaunch, reset hostCodexReset) string {
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	rpc, err := openCodexRPC(ctx, launch)
	if err != nil {
		return "failed"
	}
	defer rpc.close()
	var result struct{ Outcome string }
	if err := rpc.call("account/rateLimitResetCredit/consume", map[string]string{
		"creditId": reset.CreditID, "idempotencyKey": reset.Key,
	}, &result); err != nil || codexResetNotices[result.Outcome] == "" {
		return "failed"
	}
	return result.Outcome
}

func (s *Store) hostCodexAccount(host int64) (int64, codexQuotaResponse, string, error) {
	return s.runtimeCodexAccount(host, 0)
}
func (s *Store) runtimeCodexAccount(host, rid int64) (int64, codexQuotaResponse, string, error) {
	var quota codexQuotaResponse
	var raw, outcome string
	err := s.db.QueryRow(`
 SELECT r.id,c.quota,c.outcome FROM host_codex_accounts c
 JOIN host_runtimes r ON r.id=c.runtime_id AND r.kind='codex' JOIN hosts h ON h.id=r.host_id
 WHERE (?=0 OR (h.id=? AND r.name=r.kind)) AND (?=0 OR r.id=?) AND NOT h.revoked AND h.last_seen>? AND r.enabled AND r.ready AND c.quota<>''
 AND COALESCE(NULLIF(r.auth_mode,'runtime'),(SELECT auth_mode FROM ai_runtimes WHERE kind='codex'),'chatgpt')='chatgpt'
 ORDER BY h.id,r.id LIMIT 1`, host, host, rid, rid, time.Now().Add(-30*time.Second).Unix()).Scan(&host, &raw, &outcome)
	if err == nil {
		err = json.Unmarshal([]byte(raw), &quota)
	}
	return host, quota, outcome, err
}
