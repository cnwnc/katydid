package fetch

import (
	"encoding/json"
	"net/http"
	"strings"
)

type Server struct {
	Orchestrator *Orchestrator
}

type addRequest struct {
	Artist        string `json:"artist"`
	Album         string `json:"album"`
	Year          int    `json:"year"`
	MBID          string `json:"mbid"`
	Group         string `json:"group"`
	ReleaseArtist string `json:"release_artist"`
	ReleaseTitle  string `json:"release_title"`
}

type decideRequest struct {
	ID   string `json:"id"`
	Pick int    `json:"pick"`
	Skip bool   `json:"skip"`
}

type wantResponse struct {
	Want Want `json:"want"`
}

type wantsResponse struct {
	Wants []Want `json:"wants"`
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /viewer", s.viewer)
	mux.HandleFunc("GET /status", s.status)
	mux.HandleFunc("GET /wants", s.wants)
	mux.HandleFunc("POST /wants", s.add)
	mux.HandleFunc("GET /want", s.want)
	mux.HandleFunc("POST /want/cancel", s.cancel)
	mux.HandleFunc("POST /want/decide", s.decide)
	mux.HandleFunc("DELETE /want", s.remove)
	return mux
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	counts := map[string]int{}
	for _, want := range s.Orchestrator.Wants() {
		counts[want.State]++
	}
	writeJSON(w, http.StatusOK, map[string]any{"wants": counts})
}

func (s *Server) wants(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	out := []Want{}
	for _, want := range s.Orchestrator.Wants() {
		if state == "" || want.State == state {
			out = append(out, want)
		}
	}
	writeJSON(w, http.StatusOK, wantsResponse{Wants: out})
}

func (s *Server) want(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "id parameter is required")
		return
	}
	found, ok := s.Orchestrator.Want(id)
	if !ok {
		writeError(w, http.StatusNotFound, "no want with id "+id)
		return
	}
	writeJSON(w, http.StatusOK, wantResponse{Want: found})
}

func (s *Server) add(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req addRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "decode request body: "+err.Error())
		return
	}
	want, err := s.Orchestrator.Add(Spec{
		Artist:        req.Artist,
		Album:         req.Album,
		Year:          req.Year,
		MBID:          req.MBID,
		GroupID:       req.Group,
		ReleaseArtist: req.ReleaseArtist,
		ReleaseTitle:  req.ReleaseTitle,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, wantResponse{Want: want})
}

func (s *Server) decide(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req decideRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "decode request body: "+err.Error())
		return
	}
	if req.ID == "" {
		writeError(w, http.StatusBadRequest, "id is required")
		return
	}
	want, err := s.Orchestrator.Decide(r.Context(), req.ID, req.Pick, req.Skip)
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, wantResponse{Want: want})
}

func (s *Server) remove(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "id parameter is required")
		return
	}
	if err := s.Orchestrator.Remove(id); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// cancel takes a form POST (the viewer's kill button) or JSON; a form
// post redirects back to the list, Post/Redirect/Get style.
func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	var id string
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var req decideRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "decode request body: "+err.Error())
			return
		}
		id = req.ID
	} else {
		if err := r.ParseForm(); err != nil {
			writeError(w, http.StatusBadRequest, "parse form: "+err.Error())
			return
		}
		id = r.FormValue("id")
	}
	if id == "" {
		writeError(w, http.StatusBadRequest, "id is required")
		return
	}
	if _, err := s.Orchestrator.Cancel(id); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		http.Redirect(w, r, "/viewer", http.StatusSeeOther)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, code int, message string) {
	writeJSON(w, code, map[string]string{"error": message})
}
