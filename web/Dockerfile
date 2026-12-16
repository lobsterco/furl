FROM mirror.gcr.io/library/golang:1.27.3 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/furl-web ./cmd/furl-web

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/furl-web /furl-web
EXPOSE 8080
ENV PORT=8080
ENTRYPOINT ["/furl-web"]
