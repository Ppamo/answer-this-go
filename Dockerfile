FROM golang:1.27-trixie AS build
WORKDIR /app
COPY . .
RUN go vet ./... && go test ./... && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /answer-this-go .

FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /answer-this-go /
EXPOSE 5004
ENTRYPOINT ["/answer-this-go"]
