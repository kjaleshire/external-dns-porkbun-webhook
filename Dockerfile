FROM golang:1.27-alpine AS builder
WORKDIR /app
COPY . /app

RUN apk --no-cache add make git && make build

FROM alpine:3.25

COPY --from=builder /app/external-dns-porkbun-webhook /
COPY --from=builder /app/docker/entrypoint.sh /
ENTRYPOINT ["/entrypoint.sh"]
