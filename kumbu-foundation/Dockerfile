# kumbu — one static binary, one small image.
FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" \
      -o /kumbu ./cmd/kumbu

# Runtime needs only certs (webhooks), tzdata, and the ssh client for
# ssh:// remote hosts (kumbu execs `ssh … docker system dial-stdio`).
FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata openssh-client \
 && adduser -D -H -u 10001 kumbu \
 && mkdir /data && chown kumbu /data
COPY --from=build /kumbu /usr/local/bin/kumbu
USER kumbu
WORKDIR /data
VOLUME /data
EXPOSE 8686
ENTRYPOINT ["kumbu"]
