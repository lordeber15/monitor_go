# ---- Compilación ----
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/monitoreo .

# ---- Imagen final ----
# Debian (glibc) en vez de Alpine: el nvidia-smi que inyecta el NVIDIA Container Toolkit necesita glibc
FROM debian:13-slim
RUN apt-get update  && apt-get install -y --no-install-recommends ca-certificates tzdata wget  && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/monitoreo /usr/local/bin/monitoreo
# Usuario sin privilegios
USER 65532:65532
# El recolector de basura de Go libera memoria antes de acercarse al límite del contenedor (256 MB)
ENV GOMEMLIMIT=160MiB
EXPOSE 3900
HEALTHCHECK --interval=30s --timeout=3s --start-period=20s \
  CMD wget -qO- "http://127.0.0.1:${HEALTH_PORT:-3900}/healthz" || exit 1
ENTRYPOINT ["/usr/local/bin/monitoreo"]
