# syntax=docker/dockerfile:1
ARG GO_VERSION=1.27.3
FROM golang:${GO_VERSION} AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/dbengine ./cmd/dbengine

FROM gcr.io/distroless/static:nonroot
COPY --from=build /out/dbengine /dbengine
WORKDIR /data
ENTRYPOINT ["/dbengine"]