FROM golang:1.27.5 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s" -o /fastly-log-ingest .

# Only CA certificates, time zones and an unprivileged user. There is no shell.
FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /fastly-log-ingest /fastly-log-ingest
ENTRYPOINT ["/fastly-log-ingest"]
