package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"doppel.moe/katydid/internal/importer"
	"doppel.moe/katydid/internal/library"
	"doppel.moe/katydid/internal/llm"
	"doppel.moe/katydid/internal/match"
	"doppel.moe/katydid/internal/mb"
)

type Server struct {
	Index  *library.Index
	Import *importer.Manager
	LLM    *llm.Client
}

type StatusResponse struct {
	library.Status
}

type AlbumsResponse struct {
	Albums []library.Album `json:"albums"`
}

type CheckResponse struct {
	Findings []library.Finding `json:"findings"`
}

type ScanResponse struct {
	Status library.Status `json:"status"`
}

type ErrorResponse struct {
	Error string `json:"error"`
	URL   string `json:"url,omitempty"`
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", s.status)
	mux.HandleFunc("GET /albums", s.albums)
	mux.HandleFunc("GET /album", s.album)
	mux.HandleFunc("POST /scan", s.scan)
	mux.HandleFunc("GET /check", s.check)
	mux.HandleFunc("POST /import", s.importStart)
	mux.HandleFunc("POST /import/decide", s.importDecide)
	mux.HandleFunc("GET /decisions", s.decisions)
	mux.HandleFunc("GET /import/result", s.importResult)
	mux.HandleFunc("GET /resolve", s.resolve)
	mux.HandleFunc("POST /llm/pick", s.llmPick)
	mux.HandleFunc("POST /llm/alias", s.llmAlias)
	mux.HandleFunc("POST /retag", s.retag)
	return mux
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, StatusResponse{Status: s.Index.Status()})
}

func (s *Server) albums(w http.ResponseWriter, r *http.Request) {
	query := library.Query{
		Q:      r.URL.Query().Get("q"),
		Artist: r.URL.Query().Get("artist"),
	}
	if year := r.URL.Query().Get("year"); year != "" {
		parsed, err := strconv.Atoi(year)
		if err != nil {
			writeError(w, http.StatusBadRequest, "year must be an integer")
			return
		}
		if parsed < 0 {
			writeError(w, http.StatusBadRequest, "year must be a positive integer")
			return
		}
		query.Year = parsed
	}
	writeJSON(w, http.StatusOK, AlbumsResponse{Albums: s.Index.Albums(query)})
}

func (s *Server) album(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "id parameter is required")
		return
	}
	album, err := s.Index.Album(id)
	if err != nil {
		if errors.Is(err, library.ErrNotFound) {
			writeError(w, http.StatusNotFound, "no album with id "+id)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, album)
}

func (s *Server) scan(w http.ResponseWriter, r *http.Request) {
	if err := s.Index.Scan(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, ScanResponse{Status: s.Index.Status()})
}

func (s *Server) check(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, CheckResponse{Findings: s.Index.Check()})
}

func (s *Server) importStart(w http.ResponseWriter, r *http.Request) {
	if s.Import == nil {
		writeError(w, http.StatusServiceUnavailable, "import is not configured on this daemon")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req importer.Request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "decode request body: "+err.Error())
		return
	}
	if req.Dir == "" {
		writeError(w, http.StatusBadRequest, "dir is required")
		return
	}
	result, err := s.Import.Import(r.Context(), req)
	if err != nil {
		writeImportError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) importDecide(w http.ResponseWriter, r *http.Request) {
	if s.Import == nil {
		writeError(w, http.StatusServiceUnavailable, "import is not configured on this daemon")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req struct {
		Token      string `json:"token"`
		Pick       int    `json:"pick"`
		Skip       bool   `json:"skip"`
		Accept     bool   `json:"accept"`
		RemapFile  int    `json:"remap_file"`
		RemapTrack int    `json:"remap_track"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "decode request body: "+err.Error())
		return
	}
	if req.Token == "" {
		writeError(w, http.StatusBadRequest, "token is required")
		return
	}
	result, err := s.Import.Decide(r.Context(), req.Token, importer.DecideInput{
		Pick: req.Pick, Skip: req.Skip, Accept: req.Accept, RemapFile: req.RemapFile, RemapTrack: req.RemapTrack,
	})
	if err != nil {
		writeImportError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) importResult(w http.ResponseWriter, r *http.Request) {
	if s.Import == nil {
		writeError(w, http.StatusServiceUnavailable, "import is not configured on this daemon")
		return
	}
	request := r.URL.Query().Get("request")
	if request == "" {
		writeError(w, http.StatusBadRequest, "request parameter is required")
		return
	}
	result, found := s.Import.RecordedResult(request)
	writeJSON(w, http.StatusOK, struct {
		Found  bool            `json:"found"`
		Result importer.Result `json:"result"`
	}{Found: found, Result: result})
}

func (s *Server) decisions(w http.ResponseWriter, r *http.Request) {
	if s.Import == nil {
		writeJSON(w, http.StatusOK, struct{ Decisions []importer.Decision }{nil})
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Decisions []importer.Decision `json:"decisions"`
	}{s.Import.Decisions()})
}

func (s *Server) retag(w http.ResponseWriter, r *http.Request) {
	if s.Import == nil {
		writeError(w, http.StatusServiceUnavailable, "import is not configured on this daemon")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req struct {
		Album  string `json:"album"`
		All    bool   `json:"all"`
		Policy string `json:"policy"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "decode request body: "+err.Error())
		return
	}
	if !req.All && req.Album == "" {
		writeError(w, http.StatusBadRequest, "album or all is required")
		return
	}

	if req.All {
		writeJSON(w, http.StatusOK, struct {
			Results []importer.RetagResult `json:"results"`
		}{s.Import.RetagAll(req.Policy)})
		return
	}
	result := s.Import.Retag(req.Album, req.Policy)
	writeJSON(w, http.StatusOK, struct {
		Results []importer.RetagResult `json:"results"`
	}{[]importer.RetagResult{result}})
}

type ResolveResponse struct {
	Candidates []match.Candidate `json:"candidates"`
	Auto       bool              `json:"auto"`
}

func (s *Server) resolve(w http.ResponseWriter, r *http.Request) {
	if s.Import == nil {
		writeError(w, http.StatusServiceUnavailable, "import is not configured on this daemon")
		return
	}
	artist := r.URL.Query().Get("artist")
	album := r.URL.Query().Get("album")
	mbid := r.URL.Query().Get("mbid")
	group := r.URL.Query().Get("group")
	year := 0
	if raw := r.URL.Query().Get("year"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "year must be an integer")
			return
		}
		year = parsed
	}
	limit := 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "limit must be an integer")
			return
		}
		limit = parsed
	}
	candidates, err := s.Import.Resolve(r.Context(), artist, album, year, mbid, group, limit)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// a group query means the group is already trusted; any release
	// list is an auto answer (the top is the oldest)
	auto := len(candidates) > 0 && (group != "" || match.SpecifierAuto(candidates[0], year))
	writeJSON(w, http.StatusOK, ResolveResponse{Candidates: candidates, Auto: auto})
}

func writeImportError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, importer.ErrTargetExists):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, importer.ErrNoDecision):
		writeError(w, http.StatusNotFound, err.Error())
	default:
		var upstream *mb.HTTPError
		if errors.As(err, &upstream) {
			status := upstream.StatusCode
			if status < 100 || status > 599 {
				status = http.StatusInternalServerError
			}
			writeJSON(w, status, ErrorResponse{Error: upstream.Message(), URL: upstream.RequestURL})
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		return
	}
}

func writeError(w http.ResponseWriter, code int, message string) {
	writeJSON(w, code, ErrorResponse{Error: message})
}
