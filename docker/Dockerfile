# Build: the app and the migrator. No env file and no secret is ever copied into the image.
FROM golang:1.25-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY docs ./docs
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -o /out/app ./cmd/app \
 && CGO_ENABLED=0 GOOS=linux go build -trimpath -o /out/migrator ./cmd/migrator

# Run: a pinned alpine, a non-root user, UTC.
FROM alpine:3.22
RUN apk add --no-cache ca-certificates tzdata \
 && addgroup -S app && adduser -S -G app app
WORKDIR /app
ENV CONTAINER_MODE=1 TZ=UTC
COPY --from=builder /out/app /out/migrator ./
COPY migrations ./migrations
RUN mkdir -p uploads secrets && chown app:app uploads
USER app
EXPOSE 8080
CMD ["./app", "-mode=http"]
