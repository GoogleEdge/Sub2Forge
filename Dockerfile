FROM node:24-alpine AS frontend
WORKDIR /src/web
COPY web/package*.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

FROM golang:1.24.13-alpine AS backend
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go PLUGINS.md ./
COPY --from=frontend /src/web/dist ./web/dist
RUN CGO_ENABLED=0 go build -buildvcs=false -ldflags="-s -w" -trimpath -o /out/subops .

FROM docker:28-cli
RUN apk add --no-cache ca-certificates tzdata
COPY --from=backend /out/subops /usr/local/bin/subops
ENV OPS_STATE=/opt/sub2api-ops/state
ENTRYPOINT ["subops"]
CMD ["serve"]
