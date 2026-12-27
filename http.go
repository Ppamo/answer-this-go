package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxBody       = 256 << 10
	maxQuestion   = 2000   // characters
	maxContext    = 40_000 // characters, in all the paragraphs
	maxHistory    = 20_000 // characters, in all the questions and answers before
	totalDeadline = 2 * time.Minute
	checkDeadline = 5 * time.Second
	maxWaiting    = 1
	retryAfter    = "5" // seconds
)

// llm is a language model. Its errors are *apiError, or that of the context.
type llm interface {
	Ask(ctx context.Context, messages []message) (text string, complete bool, err error)
	Check(ctx context.Context) error
}

// apiError is an error that clients can see.
type apiError struct {
	Code    string `json:"error"`
	Message string `json:"message"`
	status  int
}

func (e *apiError) Error() string { return e.Code + ": " + e.Message }

var (
	errNoQuestion  = &apiError{"missing_question", "The question is required", http.StatusBadRequest}
	errBody        = &apiError{"invalid_body", "The body must be JSON with a question", http.StatusBadRequest}
	errType        = &apiError{"unsupported_type", "The Content-Type must be application/json", http.StatusUnsupportedMediaType}
	errLong        = &apiError{"question_too_long", "The question is over the limit of 2000 characters", http.StatusRequestEntityTooLarge}
	errTooLarge    = &apiError{"too_large", "The text around the question is too long for the model", http.StatusRequestEntityTooLarge}
	errHistory     = &apiError{"history_too_long", "The questions and answers before are over the limit of 20000 characters", http.StatusRequestEntityTooLarge}
	errBusy        = &apiError{"busy", "Other questions are being answered. Try again in a moment", http.StatusTooManyRequests}
	errKey         = &apiError{"llm_unauthorized", "LiteLLM did not accept the key of this server", http.StatusBadGateway}
	errNoModel     = &apiError{"model_missing", "LiteLLM does not offer the model that this server uses", http.StatusBadGateway}
	errNoAnswer    = &apiError{"no_answer", "The model did not give an answer", http.StatusBadGateway}
	errFailed      = &apiError{"llm_failed", "The model could not answer", http.StatusBadGateway}
	errUnavailable = &apiError{"llm_unavailable", "The model cannot be reached", http.StatusServiceUnavailable}
	errDeadline    = &apiError{"deadline_expired", "The answer took too long", http.StatusGatewayTimeout}
	errInternal    = &apiError{"internal", "The server failed", http.StatusInternalServerError}
)

type answer struct {
	Answer       string `json:"answer"`
	Complete     bool   `json:"complete"` // false if the model reached its limit
	ProcessingMS int64  `json:"processing_ms"`
}

type server struct {
	llm      llm
	deadline time.Duration
	admitted chan struct{} // the question being answered and those waiting
	turn     chan struct{} // the one being answered
}

func newServer(model llm) *server {
	return &server{
		llm:      model,
		deadline: totalDeadline,
		admitted: make(chan struct{}, 1+maxWaiting),
		turn:     make(chan struct{}, 1),
	}
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	// Only about this server: the container is fine even if the model is not.
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "healthy"})
	})
	mux.HandleFunc("GET /ready", s.ready)
	mux.HandleFunc("POST /v1/ask", s.ask)
	return mux
}

func (s *server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), checkDeadline)
	defer cancel()
	err := s.llm.Check(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		err = errUnavailable
	}
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

// ask never logs the question, the text or the answer.
func (s *server) ask(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), s.deadline)
	defer cancel()

	result, err := s.answer(ctx, w, r)
	elapsed := time.Since(start).Milliseconds()
	switch {
	case r.Context().Err() != nil:
		log.Printf("ask: cancelled by the client after %d ms", elapsed)
	case err != nil:
		log.Printf("ask: %s in %d ms", publicError(err).Code, elapsed)
		writeError(w, err)
	default:
		result.ProcessingMS = elapsed
		log.Printf("ask: ok in %d ms", elapsed)
		writeJSON(w, http.StatusOK, result)
	}
}

func (s *server) answer(ctx context.Context, w http.ResponseWriter, r *http.Request) (result answer, err error) {
	q, err := readQuestion(w, r)
	if err != nil {
		return result, err
	}
	select {
	case s.admitted <- struct{}{}:
		defer func() { <-s.admitted }()
	default:
		return result, errBusy
	}
	select {
	case s.turn <- struct{}{}:
		defer func() { <-s.turn }()
	case <-ctx.Done():
		return result, ctx.Err()
	}
	result.Answer, result.Complete, err = s.llm.Ask(ctx, q.messages())
	return result, err
}

func readQuestion(w http.ResponseWriter, r *http.Request) (q question, err error) {
	// Web pages cannot send this type to another server without its permission,
	// so they cannot use the model through the browser.
	if kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind != "application/json" {
		return q, errType
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		return q, errTooLarge
	case errors.Is(err, os.ErrDeadlineExceeded):
		return q, errDeadline
	case err != nil:
		return q, errBody
	}
	// The server's read timeout would otherwise cancel the answer.
	http.NewResponseController(w).SetReadDeadline(time.Time{})
	if err := json.Unmarshal(body, &q); err != nil {
		return q, errBody
	}
	switch {
	case strings.TrimSpace(q.Question) == "":
		return q, errNoQuestion
	case utf8.RuneCountInString(q.Question) > maxQuestion:
		return q, errLong
	case utf8.RuneCountInString(q.Previous+q.Paragraph+q.Next) > maxContext:
		return q, errTooLarge
	}
	var history int
	for _, e := range q.History {
		history += utf8.RuneCountInString(e.Question + e.Answer)
	}
	if history > maxHistory {
		return q, errHistory
	}
	return q, nil
}

func publicError(err error) *apiError {
	var public *apiError
	switch {
	case errors.As(err, &public):
		return public
	case errors.Is(err, context.DeadlineExceeded):
		return errDeadline
	default:
		return errInternal
	}
}

func writeError(w http.ResponseWriter, err error) {
	public := publicError(err)
	if public.status == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", retryAfter)
	}
	writeJSON(w, public.status, public)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}
