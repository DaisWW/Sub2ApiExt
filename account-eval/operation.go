package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
)

var errOperationExists = errors.New("duplicate run operation")
var validOperationKey = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,128}$`)

type runOperation struct {
	Key, Digest string
	Implicit    bool
}

func (s *Server) runOperation(w http.ResponseWriter, r *http.Request, payload any) (runOperation, bool) {
	key := r.Header.Get("Idempotency-Key")
	if key != "" && !validOperationKey.MatchString(key) {
		bad(w, 400, "无效的请求编号")
		return runOperation{}, false
	}
	data, err := json.Marshal(payload)
	if err != nil {
		bad(w, 400, "无效的任务参数")
		return runOperation{}, false
	}
	sum := sha256.Sum256(data)
	op := runOperation{Key: "request:" + key, Digest: hex.EncodeToString(sum[:])}
	if key == "" {
		// Legacy clients have no operation ID. Coalesce only while the batch is active.
		op.Implicit = true
		op.Key = "active:" + op.Digest
		return op, true
	}
	return op, !s.replayRun(w, r, op)
}

func (s *Server) replayRun(w http.ResponseWriter, r *http.Request, op runOperation) bool {
	var id, digest string
	err := s.store.db.QueryRowContext(r.Context(), `SELECT run_id,digest FROM run_operations WHERE key=?`, op.Key).Scan(&id, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	if err != nil {
		bad(w, 500, "无法读取请求记录")
		return true
	}
	if digest != op.Digest {
		bad(w, 409, "请求编号已用于其他任务")
		return true
	}
	run, err := s.store.run(r.Context(), id)
	if err != nil {
		bad(w, 500, "无法读取已创建的任务")
		return true
	}
	jsonReply(w, http.StatusOK, run)
	return true
}

func (s *Server) queueRun(w http.ResponseWriter, r *http.Request, op runOperation, run Run, cells []Result) {
	if err := s.store.insertRun(r.Context(), run, cells, op); err != nil {
		if errors.Is(err, errOperationExists) && s.replayRun(w, r, op) {
			return
		}
		bad(w, 500, "创建任务失败")
		return
	}
	s.engine.notify()
	jsonReply(w, http.StatusCreated, run)
}
