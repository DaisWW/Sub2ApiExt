package web

import (
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const checksURL = "http://sub2api-account-eval:8091/internal/checks"

func positiveID(v string) bool {
	n, err := strconv.ParseInt(v, 10, 64)
	return err == nil && n > 0 && strconv.FormatInt(n, 10) == v
}

func checkQuery(raw string) (string, bool) {
	q, err := url.ParseQuery(raw)
	if err != nil {
		return "", false
	}
	for key, values := range q {
		if len(values) != 1 {
			return "", false
		}
		switch key {
		case "date":
			if _, err := time.Parse(time.DateOnly, values[0]); err != nil {
				return "", false
			}
		case "group_id", "account_id":
			if !positiveID(values[0]) {
				return "", false
			}
		default:
			return "", false
		}
	}
	if q.Has("account_id") && (!q.Has("group_id") || q.Has("date")) {
		return "", false
	}
	return q.Encode(), true
}

// Only the evaluator's public projection and its isolated previews may be read.
func (s *Server) checks(w http.ResponseWriter, r *http.Request) {
	target, contentType := checksURL, "application/json"
	id := r.PathValue("id")
	if id != "" {
		if !positiveID(id) || r.URL.RawQuery != "" {
			writeError(w, 400, "预览编号无效")
			return
		}
		target, contentType = checksURL+"/preview/"+id, "text/html"
	} else if query, ok := checkQuery(r.URL.RawQuery); !ok {
		writeError(w, 400, "查询参数无效")
		return
	} else if query != "" {
		target += "?" + query
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target, nil)
	if err != nil {
		writeError(w, 500, "无法创建检测查询")
		return
	}
	resp, err := s.checkClient.Do(req)
	if err != nil {
		writeError(w, 503, "账户测评服务暂时不可用")
		return
	}
	defer resp.Body.Close()
	if id != "" && resp.StatusCode == 404 {
		http.Error(w, "预览不存在或已删除", 404)
		return
	}
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode != 200 || media != contentType {
		writeError(w, 502, "检测结果暂时不可用")
		return
	}
	const maxBody = 24 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(body) > maxBody || (id == "" && !json.Valid(body)) {
		writeError(w, 502, "检测结果过大或不完整")
		return
	}
	if id != "" {
		ancestors := s.frameAncestors
		if !strings.Contains(ancestors, "'self'") {
			ancestors = "'self' " + ancestors
		}
		w.Header().Set("Content-Security-Policy", "sandbox allow-scripts; default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src data: blob:; base-uri 'none'; form-action 'none'; frame-ancestors "+ancestors)
		w.Header().Set("Referrer-Policy", "no-referrer")
	}
	w.Header().Set("Content-Type", contentType+"; charset=utf-8")
	_, _ = w.Write(body)
}
