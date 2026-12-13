FROM golang:1.24 AS build
WORKDIR /src
COPY . .
# go mod tidy fills in go.sum on the first build (downloads are checked
# against the Go checksum database as usual).
RUN go mod tidy && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/api ./cmd/api

FROM gcr.io/distroless/static-debian12
COPY --from=build /out/api /api
EXPOSE 8080
USER nonroot
ENTRYPOINT ["/api"]
