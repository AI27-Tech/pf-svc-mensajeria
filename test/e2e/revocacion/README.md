# Prueba de extremo a extremo de la revocación de sesión (E0-T14 1b)

Levanta **dos réplicas del binario real** `cmd/mensajeria` contra moto (SNS/SQS
FIFO), Redis y Postgres reales, con una identidad falsa (JWKS RS256, snapshot de
revocadas, `obtenerSesion`, alcances) que exige el token de servicio. Es un
módulo aparte (`go.mod` propio): `go test ./...` y `go vet ./...` de la raíz no lo
ejecutan ni lo compilan, y sus dependencias no entran al `go.mod` del servicio.
Los valores del arnés (token de servicio, claves RSA) son descartables y se
generan en el proceso; no hay secretos reales.

## Qué comprueba

- `/ready` es 503 mientras el snapshot no converge, y 200 al converger.
- Una réplica sin converger no se da por fresca: rechaza una sesión revocada por
  el fallback a identidad.
- Snapshot: una sesión revocada antes de arrancar se rechaza en A y B.
- Revocación por evento (`sesion.revocada` por SNS, SQS, reemisor y Redis): 401 en
  ambas réplicas (límite de ADR 26: 30 s), sin pasar por el fallback.
- Reiniciar una réplica no rehabilita la sesión revocada.
- Con Redis pausado 20 s: fallback a identidad; identidad caída es 401
  (fail-closed).
- Con Redis pausado, `/ready` sigue en 200 en las dos réplicas ya convergidas, y
  tras `unpause` también (plataforma v0.1.18: el corte no saca réplicas del
  balanceador; la degradación la cubre el fallback).

## Cómo correrlo

Puertos libres a elección; ejemplo con Docker:

```sh
docker run -d --rm --name moto-e2e -p 15003:5000 motoserver/moto:latest
docker run -d --rm --name redis-1b -p 16381:6379 redis:7-alpine
docker run -d --rm --name pg-e2e -e POSTGRES_PASSWORD=adm -p 15435:5432 postgres:17-alpine

# desde la raíz del repo: migrar y dar login al rol de app (solo local)
DB_ADMIN_URL='postgres://postgres:adm@127.0.0.1:15435/postgres?sslmode=disable' go run ./cmd/migrate
docker exec pg-e2e psql -U postgres -c "ALTER ROLE svc_mensajeria WITH LOGIN PASSWORD 'app'"
go build -o /tmp/mensajeria ./cmd/mensajeria

cd test/e2e/revocacion
AWS_ENDPOINT_URL=http://127.0.0.1:15003 AWS_REGION=us-east-1 \
AWS_ACCESS_KEY_ID=x AWS_SECRET_ACCESS_KEY=x \
REDIS_URL=redis://127.0.0.1:16381/0 \
E2E_BIN=/tmp/mensajeria \
E2E_DB_URL='postgres://svc_mensajeria:app@127.0.0.1:15435/postgres?sslmode=disable' \
E2E_REDIS_CONTAINER=redis-1b \
E2E_LOG=/tmp/e2e.log \
go run .
```

- `E2E_REDIS_CONTAINER` (por omisión `redis-1b`): contenedor que se pausa con
  `docker pause` para forzar el canal obsoleto.
- `E2E_LOG` (opcional): prefijo del archivo de log de cada réplica (`.18081`,
  `.18082`).
- Usa los puertos 18081 y 18082 para las réplicas. Tarda ~1 min (espera un latido
  y 20 s de Redis pausado). Sale con código 0 si todo pasa.
