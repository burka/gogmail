package gmailtest

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

const (
	tokenURL = "https://oauth2.googleapis.com/token" //nolint:gosec // G101: public endpoint, not a credential.
	apiURL   = "https://gmail.googleapis.com/gmail/v1/users/me/"

	accessToken = "test-access-token"

	// https://developers.google.com/workspace/gmail/api/reference/rest/v1/users.messages/list
	defaultPageSize = 100
	maxPageSize     = 500
)

// answer records a request and finds its answer. The error says why package
// gmail has no reason to send it.
func (s *Server) answer(req *http.Request) (Response, error) {
	request, err := identify(req)
	if err != nil {
		return Response{}, err
	}
	if request != Token && !strings.Contains(req.UserAgent(), "gzip") {
		return Response{}, fmt.Errorf("asks for an uncompressed answer: no \"gzip\" in User-Agent %q", req.UserAgent())
	}
	s.requests = append(s.requests, request)
	if request != Token && req.Header.Get("Authorization") != "Bearer "+accessToken {
		return refused(http.StatusUnauthorized, "authError", "Invalid Credentials"), nil
	}
	if response, ok := s.scripted[request]; ok {
		return response, nil
	}
	query := req.URL.Query()
	switch request {
	case Token:
		return s.token(req), nil
	case ListLabels:
		return s.listLabels(), nil
	case ListMessages:
		return s.listMessages(query)
	default:
		return s.getMessage(strings.TrimPrefix(string(request), getMessage), query)
	}
}

// identify checks the method, the address and which parameters there are.
func identify(req *http.Request) (Request, error) {
	target := req.URL.Scheme + "://" + req.URL.Host + req.URL.Path
	if target == tokenURL {
		return Token, expect(req, http.MethodPost)
	}
	path, ok := strings.CutPrefix(target, apiURL)
	if !ok {
		return "", errors.New("not an address of the Gmail API or the token endpoint")
	}
	if id, ok := strings.CutPrefix(path, "messages/"); ok && !strings.Contains(id, "/") {
		return GetMessage(id), expect(req, http.MethodGet, "fields", "format")
	}
	switch path {
	case "labels":
		return ListLabels, expect(req, http.MethodGet)
	case "messages":
		return ListMessages, expect(req, http.MethodGet, "fields", "labelIds", "maxResults", "pageToken", "q")
	default:
		return "", errors.New("not a method of the Gmail API that the fake knows")
	}
}

func expect(req *http.Request, method string, parameters ...string) error {
	if req.Method != method {
		return fmt.Errorf("want method %s", method)
	}
	for name, values := range req.URL.Query() {
		if !slices.Contains(parameters, name) || len(values) != 1 {
			return fmt.Errorf("unsupported parameter %s=%q", name, values)
		}
	}
	return nil
}

// expectFields checks that an answer holds only what package gmail reads.
// https://developers.google.com/workspace/gmail/api/guides/performance#partial-response
func expectFields(query url.Values, want string) error {
	if fields := query.Get("fields"); fields != want {
		return fmt.Errorf("fields = %q, want %q", fields, want)
	}
	return nil
}

func (s *Server) listLabels() Response {
	type label struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Type string `json:"type"`
	}
	labels := []label{}
	for _, l := range s.labels {
		kind := "user"
		if l.System {
			kind = "system"
		}
		labels = append(labels, label{ID: l.ID, Name: l.Name, Type: kind})
	}
	return success(map[string]any{"labels": labels})
}

func (s *Server) listMessages(query url.Values) (Response, error) {
	label := query.Get("labelIds")
	if label == "" {
		return Response{}, errors.New("lists the whole mailbox: labelIds is missing")
	}
	after, err := receivedAfter(query.Get("q"))
	if err != nil {
		return Response{}, err
	}
	type entry struct {
		ID string `json:"id"`
	}
	var found []entry
	for _, m := range slices.Backward(s.messages) { // Gmail lists the newest first.
		if slices.Contains(m.LabelIDs, label) && m.Received.Unix() > after {
			found = append(found, entry{m.ID})
		}
	}
	size, err := number(query, "maxResults", defaultPageSize, 1, maxPageSize)
	if err != nil {
		return Response{}, err
	}
	start, err := number(query, "pageToken", 0, 0, len(found))
	if err != nil {
		return Response{}, err
	}
	if err := expectFields(query, "messages/id,nextPageToken"); err != nil {
		return Response{}, err
	}
	end := min(start+size, len(found))
	page := struct {
		Messages      []entry `json:"messages,omitempty"`
		NextPageToken string  `json:"nextPageToken,omitempty"`
	}{Messages: found[start:end]}
	if end < len(found) {
		page.NextPageToken = strconv.Itoa(end)
	}
	return success(page), nil
}

// receivedAfter understands the only search package gmail uses,
// "after:<epoch seconds>".
func receivedAfter(search string) (int64, error) {
	if search == "" {
		return math.MinInt64, nil
	}
	seconds, ok := strings.CutPrefix(search, "after:")
	after, err := strconv.ParseInt(seconds, 10, 64)
	if !ok || err != nil {
		return 0, fmt.Errorf("unsupported search %q", search)
	}
	return after, nil
}

// number reads an optional parameter between least and most.
func number(query url.Values, name string, fallback, least, most int) (int, error) {
	if !query.Has(name) {
		return fallback, nil
	}
	value, err := strconv.Atoi(query.Get(name))
	if err != nil || value < least || value > most {
		return 0, fmt.Errorf("invalid %s %q", name, query.Get(name))
	}
	return value, nil
}

func (s *Server) getMessage(id string, query url.Values) (Response, error) {
	if format := query.Get("format"); format != "raw" {
		return Response{}, fmt.Errorf("unsupported format %q", format)
	}
	if err := expectFields(query, "labelIds,raw"); err != nil {
		return Response{}, err
	}
	index := slices.IndexFunc(s.messages, func(m Message) bool { return m.ID == id })
	if index < 0 {
		return refused(http.StatusNotFound, "notFound", "Requested entity was not found."), nil
	}
	m := s.messages[index]
	return success(map[string]any{
		"labelIds": m.LabelIDs, "raw": base64.RawURLEncoding.EncodeToString(m.Raw),
	}), nil
}

func success(body any) Response { return Response{Body: encode(body)} }

// refused is an error answer in the shape of the Gmail API.
func refused(status int, reason, message string) Response {
	return Response{Status: status, Body: encode(map[string]any{"error": map[string]any{
		"code": status, "message": message, "errors": []map[string]string{{"reason": reason, "message": message}},
	}})}
}

func encode(v any) string {
	body, err := json.Marshal(v)
	if err != nil {
		panic(err) // strings and numbers always marshal
	}
	return string(body)
}

func (r Response) http(req *http.Request) *http.Response {
	status := r.Status
	if status == 0 {
		status = http.StatusOK
	}
	header := http.Header{"Content-Type": {"application/json"}}
	if r.RetryAfter != "" {
		header.Set("Retry-After", r.RetryAfter)
	}
	return &http.Response{
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		StatusCode: status,
		Proto:      "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header:        header,
		Body:          io.NopCloser(strings.NewReader(r.Body)),
		ContentLength: int64(len(r.Body)),
		Request:       req,
	}
}
