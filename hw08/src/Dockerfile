FROM golang:1.26-alpine AS build

WORKDIR /src
COPY src/go.mod src/go.sum ./
RUN go mod download

COPY src/ .
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o /server .

FROM alpine:3.22

RUN apk add --no-cache ca-certificates && adduser -D -u 10001 app

WORKDIR /app
COPY --from=build /server ./server
COPY db/mysql/schema.sql ./schema.sql

USER app
EXPOSE 8080
ENTRYPOINT ["./server"]
