// Command answer-this-go answers questions about what a person is reading,
// with a language model behind LiteLLM.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

const address = ":5004"

func main() {
	healthcheck := flag.Bool("healthcheck", false, "check a running server and exit")
	flag.Parse()

	run := serve
	if *healthcheck {
		run = checkHealth
	}
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func serve() error {
	model, err := newLiteLLM(setting("LLM_URL", "http://llm:4000"), setting("LLM_MODEL", "qwen4"), os.Getenv("LLM_API_KEY"))
	if err != nil {
		return err
	}
	server := &http.Server{
		Addr:              address,
		Handler:           newServer(model).handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		timeout, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		server.Shutdown(timeout)
	}()

	log.Printf("listening on %s, with the model %s at %s", address, model.model, model.url)
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func setting(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

// checkHealth backs the container's health check: the image has no shell or curl.
func checkHealth() error {
	client := http.Client{Timeout: 3 * time.Second}
	response, err := client.Get("http://127.0.0.1" + address + "/health")
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return errors.New(response.Status)
	}
	return nil
}
