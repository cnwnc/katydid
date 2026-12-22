package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"doppel.moe/katydid/internal/api"
	"doppel.moe/katydid/internal/importer"
	"doppel.moe/katydid/internal/library"
)

type Client struct {
	hc *http.Client
}

// RequestError describes a non-2xx response from the local API.
type RequestError struct {
	Method  string
	Path    string
	Status  string
	Message string
	Body    string
	URL     string
}

func (e *RequestError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("%s %s: %s", e.Method, e.Path, e.Message)
	}
	return fmt.Sprintf("%s %s: status %s", e.Method, e.Path, e.Status)
}

// ErrorBody renders the error as a compact JSON object when a message is
// available, otherwise it returns the raw response body.
func (e *RequestError) ErrorBody() string {
	if e.Message != "" {
		quoted, err := json.Marshal(e.Message)
		if err == nil {
			return fmt.Sprintf(`{"error": %s}`, quoted)
		}
	}
	return e.Body
}

const maxErrorBodyBytes = 1 << 20

func Dial(socket string) *Client {
	return &Client{hc: &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return net.Dial("unix", socket)
			},
		},
	}}
}

func (c *Client) Status() (api.StatusResponse, error) {
	var out api.StatusResponse
	return out, c.get("/status", &out)
}

func (c *Client) Albums(query library.Query) (api.AlbumsResponse, error) {
	params := []string{}
	if query.Q != "" {
		params = append(params, "q="+url.QueryEscape(query.Q))
	}
	if query.Artist != "" {
		params = append(params, "artist="+url.QueryEscape(query.Artist))
	}
	if query.Year != 0 {
		params = append(params, "year="+fmt.Sprint(query.Year))
	}
	path := "/albums"
	if len(params) > 0 {
		path += "?" + strings.Join(params, "&")
	}
	var out api.AlbumsResponse
	return out, c.get(path, &out)
}

func (c *Client) Album(id string) (library.Album, error) {
	var out library.Album
	return out, c.get("/album?id="+url.QueryEscape(id), &out)
}

func (c *Client) Scan() (api.ScanResponse, error) {
	var out api.ScanResponse
	return out, c.post("/scan", &out)
}

func (c *Client) Check() (api.CheckResponse, error) {
	var out api.CheckResponse
	return out, c.get("/check", &out)
}

func (c *Client) Import(req importer.Request) (importer.Result, error) {
	var out importer.Result
	return out, c.postJSON("/import", req, &out)
}

func (c *Client) Decide(token string, in importer.DecideInput) (importer.Result, error) {
	return c.DecideFull(token, in)
}

// DecideFull sends the full decide input: picks, adds a remap pair,
// accepts the current pairing, or skips.
func (c *Client) DecideFull(token string, in importer.DecideInput) (importer.Result, error) {
	body := struct {
		importer.DecideInput
		Token string `json:"token"`
	}{DecideInput: in, Token: token}
	var out importer.Result
	return out, c.postJSON("/import/decide", body, &out)
}

type RetagResponse struct {
	Results []importer.RetagResult `json:"results"`
}

func (c *Client) Retag(album string, all bool, policyName string) (RetagResponse, error) {
	body := struct {
		Album  string `json:"album,omitempty"`
		All    bool   `json:"all,omitempty"`
		Policy string `json:"policy,omitempty"`
	}{Album: album, All: all, Policy: policyName}
	var out RetagResponse
	return out, c.postJSON("/retag", body, &out)
}

func (c *Client) get(path string, out any) error {
	return c.do(http.MethodGet, path, out)
}

func (c *Client) post(path string, out any) error {
	return c.do(http.MethodPost, path, out)
}

func (c *Client) postJSON(path string, body, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("encode %s: %w", path, err)
	}
	return c.doWithBody(http.MethodPost, path, data, out)
}

func (c *Client) do(method, path string, out any) error {
	return c.doWithBody(method, path, nil, out)
}

func (c *Client) doWithBody(method, path string, body []byte, out any) error {
	req, err := http.NewRequest(method, "http://katydid"+path, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build request %s %s: %w", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	// any 2xx is success: fetchd answers 201 on POST /wants
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		if err != nil {
			return fmt.Errorf("%s %s: read response: %w", method, path, err)
		}
		reqErr := &RequestError{
			Method: method,
			Path:   path,
			Status: resp.Status,
			Body:   string(data),
		}
		var errBody api.ErrorResponse
		if err := json.Unmarshal(data, &errBody); err == nil {
			reqErr.Message = errBody.Error
			reqErr.URL = errBody.URL
		}
		return reqErr
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("%s %s: decode response: %w", method, path, err)
	}
	return nil
}

func (c *Client) Resolve(artist, album string, year int, mbid string) (api.ResolveResponse, error) {
	return c.ResolveLimit(artist, album, year, mbid, 0)
}

// ResolveLimit caps the candidate list; zero or less uses the server default.
func (c *Client) ResolveLimit(artist, album string, year int, mbid string, limit int) (api.ResolveResponse, error) {
	params := []string{"artist=" + url.QueryEscape(artist), "album=" + url.QueryEscape(album)}
	if year != 0 {
		params = append(params, "year="+fmt.Sprint(year))
	}
	if mbid != "" {
		params = append(params, "mbid="+url.QueryEscape(mbid))
	}
	if limit > 0 {
		params = append(params, "limit="+fmt.Sprint(limit))
	}
	var out api.ResolveResponse
	return out, c.get("/resolve?"+strings.Join(params, "&"), &out)
}

func (c *Client) Decisions() ([]importer.Decision, error) {
	var out struct {
		Decisions []importer.Decision `json:"decisions"`
	}
	return out.Decisions, c.get("/decisions", &out)
}

// RecordedResult fetches the outcome recorded for an import request id.
func (c *Client) RecordedResult(request string) (importer.Result, bool) {
	var out struct {
		Found  bool            `json:"found"`
		Result importer.Result `json:"result"`
	}
	if err := c.get("/import/result?request="+url.QueryEscape(request), &out); err != nil {
		return importer.Result{}, false
	}
	return out.Result, out.Found
}

// ResolveGroup ranks the releases of a release group; the top is the
// oldest, which the fetcher defaults to.
func (c *Client) ResolveGroup(group string) (api.ResolveResponse, error) {
	var out api.ResolveResponse
	return out, c.get("/resolve?group="+url.QueryEscape(group), &out)
}

// WantSpec queues a fetch on the fetchd socket; Group or MBID pin the
// identity so the fetcher never re-guesses it.
type WantSpec struct {
	Artist        string `json:"artist"`
	Album         string `json:"album"`
	Year          int    `json:"year,omitempty"`
	MBID          string `json:"mbid,omitempty"`
	Group         string `json:"group,omitempty"`
	ReleaseArtist string `json:"release_artist,omitempty"`
	ReleaseTitle  string `json:"release_title,omitempty"`
}

// WantReply is the slice of a fetchd want the CLI prints.
type WantReply struct {
	ID            string `json:"id"`
	Artist        string `json:"artist"`
	Album         string `json:"album"`
	ReleaseArtist string `json:"release_artist"`
	ReleaseTitle  string `json:"release_title"`
	State         string `json:"state"`
	Error         string `json:"error"`
}

type wantEnvelope struct {
	Want WantReply `json:"want"`
}

// AddWant posts to a fetchd socket; dial cli.Dial(fetchd socket) for
// it, the katyd socket has no wants.
func (c *Client) AddWant(spec WantSpec) (WantReply, error) {
	var out wantEnvelope
	if err := c.postJSON("/wants", spec, &out); err != nil {
		return WantReply{}, err
	}
	return out.Want, nil
}

// Wants lists the fetchd queue, for skipping lines that are already
// queued.
func (c *Client) Wants() ([]WantReply, error) {
	var out struct {
		Wants []WantReply `json:"wants"`
	}
	if err := c.get("/wants", &out); err != nil {
		return nil, err
	}
	return out.Wants, nil
}

// LLMPickOption is one MusicBrainz candidate offered to the model.
type LLMPickOption struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Artist string `json:"artist"`
	Date   string `json:"date,omitempty"`
	Tracks int    `json:"tracks,omitempty"`
	Type   string `json:"type,omitempty"`
}

type LLMPickReply struct {
	Pick string `json:"pick"`
	Note string `json:"note,omitempty"`
}

// LLMPick asks katyd to have the configured model choose among real
// MusicBrainz candidates; an empty Pick means none matched.
func (c *Client) LLMPick(request string, options []LLMPickOption) (LLMPickReply, error) {
	var out LLMPickReply
	body := struct {
		Request string          `json:"request"`
		Options []LLMPickOption `json:"options"`
	}{Request: request, Options: options}
	return out, c.postJSON("/llm/pick", body, &out)
}

type LLMAliasVariant struct {
	Artist string `json:"artist"`
	Album  string `json:"album"`
}

type LLMAliasReply struct {
	Variants []LLMAliasVariant `json:"variants"`
}

// LLMAlias asks katyd for respellings of an unresolvable artist/album
// pair; the variants are re-searched, never trusted directly.
func (c *Client) LLMAlias(artist, album string) (LLMAliasReply, error) {
	var out LLMAliasReply
	body := struct {
		Artist string `json:"artist"`
		Album  string `json:"album"`
	}{Artist: artist, Album: album}
	return out, c.postJSON("/llm/alias", body, &out)
}
