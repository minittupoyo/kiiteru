FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY web ./web
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /kiiteru .
RUN mkdir /data

# distroless/static includes CA certificates (needed for HTTPS to MusicBrainz).
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /kiiteru /kiiteru
COPY --from=build --chown=65532:65532 /data /data
ENV KIITERU_DB=/data/kiiteru.db KIITERU_ADDR=:8080
VOLUME /data
EXPOSE 8080
ENTRYPOINT ["/kiiteru"]
