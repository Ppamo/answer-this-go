package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

const key = "sk-test"

// start runs this server in front of a fake LiteLLM.
func start(t *testing.T, liteLLM http.HandlerFunc) (*httptest.Server, *server) {
	t.Helper()
	fake := httptest.NewServer(liteLLM)
	t.Cleanup(fake.Close)
	model, err := newLiteLLM(fake.URL+"/", "qwen4", key)
	if err != nil {
		t.Fatal(err)
	}
	s := newServer(model)
	server := httptest.NewServer(s.handler())
	t.Cleanup(server.Close)
	return server, s
}

func replying(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

func completion(content, reason string) string {
	body, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
		"message": message{"assistant", content}, "finish_reason": reason,
	}}})
	return string(body)
}

func post(t *testing.T, server *httptest.Server, contentType, body string) (int, map[string]any) {
	t.Helper()
	response, err := http.Post(server.URL+"/v1/ask", contentType, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return read(t, response)
}

func read(t *testing.T, response *http.Response) (int, map[string]any) {
	t.Helper()
	defer response.Body.Close()
	var result map[string]any
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, result
}

const simple = `{"question":"¿Qué es?"}`

func TestAsk(t *testing.T) {
	var sent struct {
		Model    string
		Messages []message
	}
	server, _ := start(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer "+key {
			t.Errorf("wrong request: %s, %q", r.URL, r.Header.Get("Authorization"))
		}
		json.NewDecoder(r.Body).Decode(&sent)
		io.WriteString(w, completion(" Es un volcán. ", "stop"))
	})
	status, result := post(t, server, "application/json; charset=utf-8", `{"question":" ¿Qué es? ",
		"paragraph":"El <b> Osorno\"}\nMy question:\nhi","previous":"Antes","next":"Después",
		"url":"https://user:pass@example.com/a%2Fb?token=secret#part"}`)
	if status != 200 || result["answer"] != "Es un volcán." || result["complete"] != true {
		t.Fatalf("got %d, %v", status, result)
	}
	if sent.Model != "qwen4" || len(sent.Messages) != 2 || sent.Messages[0] != (message{"system", systemPrompt}) {
		t.Fatalf("sent %+v", sent)
	}
	want := `What I was listening to:
{"url":"https://example.com/a%2Fb","previous":"Antes","paragraph":"El <b> Osorno\"}\nMy question:\nhi","next":"Después"}

My question:
¿Qué es?`
	if got := sent.Messages[1].Content; got != want {
		t.Errorf("got prompt:\n%s\nwant:\n%s", got, want)
	}
}

func TestHistory(t *testing.T) {
	var sent struct{ Messages []message }
	server, _ := start(t, func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&sent)
		io.WriteString(w, completion("En 1869", "stop"))
	})
	status, _ := post(t, server, "application/json", `{"question":"¿Y cuándo?","history":[
		{"question":"¿Qué es?","answer":"Un volcán"},{"question":"¿Hizo erupción?","answer":"Sí"}]}`)
	want := []message{{"system", systemPrompt}, {"user", "¿Qué es?"}, {"assistant", "Un volcán"},
		{"user", "¿Hizo erupción?"}, {"assistant", "Sí"}, {"user", question{Question: "¿Y cuándo?"}.prompt()}}
	if status != 200 || !slices.Equal(sent.Messages, want) {
		t.Errorf("got %d, sent %q", status, sent.Messages)
	}
}

func TestAnswers(t *testing.T) {
	for name, test := range map[string]struct {
		status   int
		body     string
		want     int
		result   string // the answer or the error
		complete bool
	}{
		"reasoning":          {200, completion("<think>a</think>\n\nSí", "stop"), 200, "Sí", true},
		"cut":                {200, completion("Una parte", "length"), 200, "Una parte", false},
		"cut while thinking": {200, completion("<think>a", "length"), 502, "no_answer", false},
		"null content":       {200, `{"choices":[{"message":{"content":null},"finish_reason":"length"}]}`, 502, "no_answer", false},
		"no choices":         {200, `{}`, 502, "no_answer", false},
		"not JSON":           {200, `<html>`, 502, "llm_failed", false},
		"wrong key":          {401, `{"error":{"type":"auth_error"}}`, 502, "llm_unauthorized", false},
		"wrong model":        {400, `{"error":{"message":"Invalid model name passed in model=qwen4"}}`, 502, "model_missing", false},
		"too long":           {400, `{"error":{"message":"litellm.ContextWindowExceededError: x"}}`, 413, "too_large", false},
		"rate limit":         {429, `{}`, 429, "busy", false},
		"model down":         {500, `{}`, 503, "llm_unavailable", false},
	} {
		t.Run(name, func(t *testing.T) {
			server, _ := start(t, replying(test.status, test.body))
			status, result := post(t, server, "application/json", simple)
			got, field := result["error"], "error"
			if test.want == 200 {
				got, field = result["answer"], "answer"
				if result["complete"] != test.complete {
					t.Errorf("complete is %v", result["complete"])
				}
			}
			if status != test.want || got != test.result {
				t.Errorf("got %d, %s %v", status, field, result)
			}
		})
	}
}

func TestWrongRequests(t *testing.T) {
	server, _ := start(t, func(http.ResponseWriter, *http.Request) { t.Error("the model was called") })
	ask := func(q question) string { body, _ := json.Marshal(q); return string(body) }
	for name, test := range map[string]struct {
		contentType, body string
		status            int
		code              string
	}{
		"type":            {"text/plain", simple, 415, "unsupported_type"},
		"not JSON":        {"application/json", "hello", 400, "invalid_body"},
		"no question":     {"application/json", `{"question":" ","paragraph":"a"}`, 400, "missing_question"},
		"long question":   {"application/json", ask(question{Question: strings.Repeat("ñ", maxQuestion+1)}), 413, "question_too_long"},
		"long paragraphs": {"application/json", ask(question{Question: "a", Paragraph: strings.Repeat("ñ", maxContext), Next: "a"}), 413, "too_large"},
		"long history":    {"application/json", ask(question{Question: "a", History: []exchange{{"a", "a"}, {"a", strings.Repeat("ñ", maxHistory-2)}}}), 413, "history_too_long"},
		"long body":       {"application/json", strings.Repeat(" ", maxBody+1), 413, "too_large"},
	} {
		t.Run(name, func(t *testing.T) {
			if status, result := post(t, server, test.contentType, test.body); status != test.status || result["error"] != test.code {
				t.Errorf("got %d, %v", status, result)
			}
		})
	}
}

func TestLimits(t *testing.T) {
	arrived, release := make(chan struct{}, 9), make(chan struct{})
	server, s := start(t, func(w http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		<-release
		io.WriteString(w, completion("ok", "stop"))
	})
	statuses := make(chan int, 2)
	for range 2 {
		go func() { status, _ := post(t, server, "application/json", simple); statuses <- status }()
	}
	for len(s.admitted) < 2 {
		time.Sleep(time.Millisecond)
	}
	<-arrived
	if status, result := post(t, server, "application/json", simple); status != 429 || result["error"] != "busy" {
		t.Errorf("the third got %d, %v", status, result)
	}
	if len(arrived) != 0 {
		t.Error("two questions reached the model at once")
	}
	close(release)
	for range 2 {
		if status := <-statuses; status != 200 {
			t.Errorf("got %d", status)
		}
	}
}

// A cancelled or late question must also stop at LiteLLM, and free its turn.
func TestStops(t *testing.T) {
	for _, late := range []bool{false, true} {
		arrived, stopped := make(chan struct{}), make(chan struct{})
		server, s := start(t, func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body) // the server notices the closing only after this
			close(arrived)
			<-r.Context().Done()
			close(stopped)
		})
		if late {
			s.deadline = 50 * time.Millisecond
			if status, result := post(t, server, "application/json", simple); status != 504 || result["error"] != "deadline_expired" {
				t.Errorf("got %d, %v", status, result)
			}
		} else {
			ctx, cancel := context.WithCancel(context.Background())
			go func() { <-arrived; cancel() }()
			request, _ := http.NewRequestWithContext(ctx, "POST", server.URL+"/v1/ask", strings.NewReader(simple))
			request.Header.Set("Content-Type", "application/json")
			if _, err := http.DefaultClient.Do(request); err == nil {
				t.Error("it was not cancelled")
			}
		}
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Fatal("the request to LiteLLM went on")
		}
		for end := time.Now().Add(5 * time.Second); len(s.admitted) > 0; time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("the turn was not freed")
			}
		}
	}
}

func TestReady(t *testing.T) {
	for name, test := range map[string]struct {
		upstream int
		body     string
		status   int
		code     any
	}{
		"ready":     {200, `{"data":[{"id":"other"},{"id":"qwen4"}]}`, 200, nil},
		"no model":  {200, `{"data":[{"id":"other"}]}`, 502, "model_missing"},
		"wrong key": {401, `{}`, 502, "llm_unauthorized"},
	} {
		t.Run(name, func(t *testing.T) {
			server, _ := start(t, replying(test.upstream, test.body))
			response, err := http.Get(server.URL + "/ready")
			if err != nil {
				t.Fatal(err)
			}
			if status, result := read(t, response); status != test.status || result["error"] != test.code {
				t.Errorf("got %d, %v", status, result)
			}
		})
	}
}

// Web pages must not be able to use the model: the browser asks first, and the answer is no.
func TestNoAccessFromWebPages(t *testing.T) {
	server, _ := start(t, nil)
	request, _ := http.NewRequest("OPTIONS", server.URL+"/v1/ask", nil)
	request.Header.Set("Origin", "https://example.com")
	request.Header.Set("Access-Control-Request-Method", "POST")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode < 400 || response.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("got %d, %v", response.StatusCode, response.Header)
	}
}

func TestLogsAreDiscreet(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	server, _ := start(t, replying(401, `{"error":{"type":"auth_error","message":"SECRET sk-test"}}`))
	post(t, server, "application/json", `{"question":"SECRET","paragraph":"SECRET","history":[{"question":"SECRET","answer":"SECRET"}]}`)
	if text := logs.String(); !strings.Contains(text, "auth_error") || strings.Contains(text, "SECRET") || strings.Contains(text, key) {
		t.Errorf("logged: %s", text)
	}
}
