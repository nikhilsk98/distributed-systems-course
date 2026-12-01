# Multi-stage build: static Go binary on distroless.
FROM golang:1.24 AS build
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /kvnode ./cmd/kvnode

FROM gcr.io/distroless/static-debian12
COPY --from=build /kvnode /kvnode
EXPOSE 8080
ENTRYPOINT ["/kvnode"]
