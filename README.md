# ANSWER THIS - GO

Answers questions about what a person is reading, for the local network. It adds the paragraph they were at to the question, and asks a language model behind [LiteLLM](https://docs.litellm.ai/). It is a companion of Read-This, which reads aloud, and Listen-This, which turns the spoken question into text.

There is no authentication: anyone on the network can use the server, and so the model. Do not forward its port to the internet. The questions, the text and the answers are never logged here; what LiteLLM keeps depends on its own settings.

## Run

It needs Docker, and a key of LiteLLM that can use the model.

```sh
cp .env.example .env    # then set LLM_API_KEY, and the rest if needed
docker compose up -d --build
curl http://monet.ppamo:5004/ready
```

To try it:

```sh
curl http://monet.ppamo:5004/v1/ask -H 'Content-Type: application/json' -d '{
  "question": "¿Qué es un estratovolcán?",
  "paragraph": "El Osorno es un estratovolcán de la Región de Los Lagos.",
  "url": "https://example.com/osorno"
}'
```

## API

| Request | Response |
|---|---|
| `GET /health` | 200 while this server runs |
| `GET /ready` | 200 if LiteLLM can be reached, accepts the key and offers the model. It does not run the model |
| `POST /v1/ask` | JSON with `answer`, `complete` (false if the answer was cut) and `processing_ms` |

The body of `/v1/ask` is JSON. Only `question` is required:

| Field | Content | Limit |
|---|---|---|
| `question` | The question | 2,000 characters |
| `paragraph` | What was being read | 40,000 characters among the three paragraphs |
| `previous`, `next` | The paragraphs around it | The same |
| `url` | Where it comes from. The model sees it without its parameters, and cannot open it | |
| `history` | The questions and answers before this one, the oldest first: `[{"question": "…", "answer": "…"}]` | 20,000 characters in total |

The server does not remember anything: the client sends the `history` that it wants the model to know.

Errors are JSON with `error` and `message`. One question is answered at a time and another one can wait; more get a 429. After two minutes the answer is a 504. Closing the connection cancels the question.

Web pages cannot use the server from a browser, because it does not allow other origins. A browser extension can, with permission for this host.

## Settings

They go in `.env`:

| Variable | Default |
|---|---|
| `ANSWER_BIND_IP` | None. LAN address where the port is published |
| `LLM_API_KEY` | None. The key of LiteLLM |
| `LLM_MODEL` | `qwen4`. The name that LiteLLM gives to the model |
| `LLM_URL` | `http://llm:4000` |

The instructions for the model are in `prompt.go`.

## Development

```sh
go test -race ./...    # with a fake LiteLLM
```
