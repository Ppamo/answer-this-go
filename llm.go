package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

const (
	maxTokens   = 4096    // of the answer, and of the reasoning if the model does it
	maxResponse = 4 << 20 // bytes
)

// liteLLM talks to LiteLLM, which has the API of OpenAI. Its errors are
// *apiError, or that of the context.
type liteLLM struct {
	url, model, key string
	client          *http.Client
}

func newLiteLLM(address, model, key string) (*liteLLM, error) {
	u, err := url.Parse(address)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("LLM_URL must be an address such as http://llm:4000")
	}
	if key == "" {
		return nil, errors.New("LLM_API_KEY is required")
	}
	return &liteLLM{strings.TrimRight(address, "/"), model, key, &http.Client{}}, nil
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Ask returns the answer, and whether it is complete.
func (l *liteLLM) Ask(ctx context.Context, system, prompt string) (text string, complete bool, err error) {
	var result struct {
		Choices []struct {
			Message      message `json:"message"`
			FinishReason string  `json:"finish_reason"`
		} `json:"choices"`
	}
	err = l.call(ctx, "POST", "/v1/chat/completions", map[string]any{
		"model":      l.model,
		"messages":   []message{{"system", system}, {"user", prompt}},
		"max_tokens": maxTokens,
	}, &result)
	if err != nil {
		return "", false, err
	}
	if len(result.Choices) == 0 {
		return "", false, errNoAnswer
	}
	choice := result.Choices[0]
	if text = withoutReasoning(choice.Message.Content); text == "" {
		log.Printf("the model gave no text: finish_reason %q", choice.FinishReason)
		return "", false, errNoAnswer
	}
	return text, choice.FinishReason != "length", nil
}

// Check tells whether the model can be used, without running it.
func (l *liteLLM) Check(ctx context.Context) error {
	var result struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := l.call(ctx, "GET", "/v1/models", nil, &result); err != nil {
		return err
	}
	var names []string
	for _, model := range result.Data {
		names = append(names, model.ID)
	}
	if !slices.Contains(names, l.model) {
		log.Printf("LiteLLM does not offer %q to this key, only %q", l.model, names)
		return errNoModel
	}
	return nil
}

func (l *liteLLM) call(ctx context.Context, method, path string, body, result any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, l.url+path, reader)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+l.key)
	request.Header.Set("Content-Type", "application/json")
	response, err := l.client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log.Printf("LiteLLM: %s", err)
		return errUnavailable
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, maxResponse))
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		log.Printf("LiteLLM: %s", err)
		return errUnavailable
	case response.StatusCode != http.StatusOK:
		return failure(response.StatusCode, data)
	}
	if err := json.Unmarshal(data, result); err != nil {
		log.Printf("LiteLLM: %s", err)
		return errFailed
	}
	return nil
}

// failure logs only the kind of error: its message can quote the question or part of the key.
func failure(status int, body []byte) error {
	var details struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	json.Unmarshal(body, &details)
	log.Printf("LiteLLM answered with status %d, type %q", status, details.Error.Type)
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return errKey
	case status == http.StatusNotFound || bytes.Contains(body, []byte("Invalid model name")):
		return errNoModel
	case bytes.Contains(body, []byte("ContextWindowExceeded")):
		return errTooLarge
	case status == http.StatusTooManyRequests:
		return errBusy
	case status >= 500:
		return errUnavailable
	}
	return errFailed
}

// withoutReasoning removes what some models write before the answer. LiteLLM
// usually takes it out, depending on how the model is served.
func withoutReasoning(text string) string {
	text = strings.TrimSpace(text)
	if _, answer, found := strings.Cut(text, "</think>"); found {
		return strings.TrimSpace(answer)
	}
	if strings.HasPrefix(text, "<think>") {
		return "" // cut before the answer
	}
	return text
}
