package api

import (
	"encoding/json"
	"errors"
	"github.com/k6nfmm7dbr-commits/sbx/internal/forward"
	"net/http"
	"strconv"
	"strings"
)

func (s *Server) SetForwardStore(v *forward.Store) { s.forward = v }
func (s *Server) handleForward(w http.ResponseWriter, r *http.Request) {
	if s.forward == nil {
		s.sendJSON(w, r, 503, map[string]string{"error": "forward unavailable"})
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/api/port-forwards")
	p = strings.Trim(p, "/")
	if p == "" {
		switch r.Method {
		case http.MethodGet:
			rows, e := s.forward.List(r.Context())
			if e != nil {
				s.sendJSON(w, r, 500, map[string]string{"error": "list failed"})
				return
			}
			s.sendJSON(w, r, 200, map[string]any{"rules": rows})
		case http.MethodPost:
			var x forward.Rule
			if json.NewDecoder(r.Body).Decode(&x) != nil {
				s.sendJSON(w, r, 400, map[string]string{"error": "invalid json"})
				return
			}
			x.Enabled = true
			v, e := s.forward.Create(r.Context(), x)
			if e != nil {
				s.forwardError(w, r, e)
				return
			}
			s.sendJSON(w, r, 200, v)
		default:
			s.sendJSON(w, r, 405, nil)
		}
		return
	}
	parts := strings.Split(p, "/")
	id, e := strconv.ParseInt(parts[0], 10, 64)
	if e != nil {
		s.sendJSON(w, r, 400, map[string]string{"error": "invalid id"})
		return
	}
	if len(parts) == 2 && parts[1] == "toggle" && r.Method == http.MethodPost {
		var x struct {
			Enabled bool `json:"enabled"`
		}
		if json.NewDecoder(r.Body).Decode(&x) != nil {
			s.sendJSON(w, r, 400, nil)
			return
		}
		if e = s.forward.SetEnabled(r.Context(), id, x.Enabled); e != nil {
			s.forwardError(w, r, e)
			return
		}
		s.sendJSON(w, r, 200, map[string]bool{"ok": true})
		return
	}
	if len(parts) != 1 {
		s.sendJSON(w, r, 404, nil)
		return
	}
	switch r.Method {
	case http.MethodDelete:
		e = s.forward.Delete(r.Context(), id)
	case http.MethodPut:
		var x forward.Rule
		if json.NewDecoder(r.Body).Decode(&x) != nil {
			s.sendJSON(w, r, 400, nil)
			return
		}
		x.ID = id
		_, e = s.forward.Update(r.Context(), x)
	default:
		s.sendJSON(w, r, 405, nil)
		return
	}
	if e != nil {
		s.forwardError(w, r, e)
		return
	}
	s.sendJSON(w, r, 200, map[string]bool{"ok": true})
}
func (s *Server) forwardError(w http.ResponseWriter, r *http.Request, e error) {
	code := 500
	if errors.Is(e, forward.ErrInvalid) {
		code = 400
	}
	if errors.Is(e, forward.ErrConflict) {
		code = 409
	}
	if errors.Is(e, forward.ErrNotFound) {
		code = 404
	}
	s.sendJSON(w, r, code, map[string]string{"error": e.Error()})
}
