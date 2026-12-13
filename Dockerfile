FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/playback-gate ./cmd/playback-gate && mkdir /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/playback-gate /playback-gate
COPY --from=build --chown=nonroot:nonroot /out/data /data
EXPOSE 8080
VOLUME /data
ENTRYPOINT ["/playback-gate", "-db", "/data/playback-gate.db"]
