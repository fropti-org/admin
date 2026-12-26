ARG ARTIFACTS=artifacts

FROM golang:1.26.3-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY docs/embed.go docs/fropti-admin-openapi.yaml ./docs/
COPY backend/cmd ./backend/cmd
COPY backend/internal ./backend/internal
RUN CGO_ENABLED=0 go build -trimpath -o /out/fropti-admin ./backend/cmd/fropti-admin \
    && cp /etc/ssl/certs/ca-certificates.crt /out/ca-certificates.crt

FROM scratch AS artifacts
COPY --from=build /out/ /

FROM ${ARTIFACTS} AS selected-artifacts

FROM scratch AS runtime
COPY --from=selected-artifacts /fropti-admin /usr/local/bin/fropti-admin
COPY --from=selected-artifacts /ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/fropti-admin"]
