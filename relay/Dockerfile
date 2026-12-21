FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod main.go session.go ntfy.go intercom.go alerts.go google.go ./
RUN CGO_ENABLED=0 go build -trimpath -o /ringoff-relay .

FROM alpine:3
RUN apk add --no-cache ca-certificates && adduser -D -u 10001 relay && mkdir /data && chown relay:relay /data
COPY --from=build /ringoff-relay /usr/local/bin/ringoff-relay
USER relay
EXPOSE 8787
ENTRYPOINT ["/usr/local/bin/ringoff-relay"]
