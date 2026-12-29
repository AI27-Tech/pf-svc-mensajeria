# pf-svc-mensajeria

Módulo de la **conversación de negocio** entre el cliente y AI27: su enrutamiento
a una bandeja compartida, el reclamo que autoriza a responder, el orden canónico
de sus mensajes, su auditoría, y la mampara de despacho a proveedores externos
(`docs/arquitectura/services/mensajeria.md` (a)). Capa de soporte; vive en su
**propio deployable** `mensajeria` por aislamiento de falla frente a proveedores
externos (ADR 17/29, DEC-050), no por volumen.

Estado: conversación de viaje y de solicitud, reclamo, bandeja, emergencia y
revocación de sesión implementadas. Contrato fijado en `pf-pkg-contracts`
`v0.1.0-tracer.46` y plantilla `pf-pkg-platform-go` `v0.1.20` (ver `go.mod`).
Pendientes de producto o plataforma al final de este documento.

Idioma: prosa, comentarios y commits en español (México); identificadores en
inglés salvo sustantivos de dominio (`naming-conventions.md`, DEC-024).

## Superficie pública (`mensajeria.go`)

- `New(Pools, Deps)` — recibe **dos pools del mismo rol `svc_mensajeria`**: `Chat`
  (ruta de conversación) y `Despacho` (mampara, presupuesto propio).
- `Routes(mux)` — monta los handlers de conversación, bandeja y emergencia (ver
  "Rutas"). El `bff` antepone `auth.Middleware`; los claims llegan en el contexto.
- `Workers()` — relay de outbox y los consumidores durables (ver "Consumidores"),
  según lo que la raíz inyecte (`Publisher`, `Subscriber`, `Alcances`,
  `Broadcaster`).
- `Emergencias()` — superficie de emergencia que usan las rutas.
- `Revocacion()` — el `RevocationChecker` que la raíz pasa a `auth.Middleware`.
- **Sin `Consultas()`**: la única arista entrante (`bff → mensajeria`) es siempre
  HTTP, no hay consumidor en proceso.

## Rutas

Bajo `/api/v1` (`adapters/http/{conversacion,bandejas,emergencias}`):

- **Conversación:** `GET /viajes/{id}/conversacion`,
  `GET /solicitudes/{id}/conversacion`, `GET /conversaciones/{id}`,
  `GET|POST /conversaciones/{id}/mensajes`, `POST .../atendida`,
  `POST .../recibos/entregado`, `POST .../recibos/leido`, `POST .../reclamos`,
  `DELETE .../reclamos/{rid}`, `POST .../transferencias`,
  `GET /auditoria/conversaciones/{id}`.
- **Bandeja:** `GET /bandeja/trabajo`, `GET /bandeja/solicitudes`,
  `GET /bandejas/{id}/trabajo`, `GET /bandeja/emergencias`.
- **Emergencia:** `GET|POST /viajes/{id}/emergencias`,
  `POST /viajes/{id}/emergencias/{eid}/{cierre|resolucion|notas}`,
  `GET /emergencias/{eid}`, `GET /emergencias/{eid}/notas`,
  `POST /emergencias/{eid}/{cierre|resolucion}`.

Las firmas y los cuerpos salen de `mensajeria.yaml` en `pf-pkg-contracts`.

## Consumidores durables

Los registra `New` cuando la raíz inyecta `Deps.Subscriber`:

| Consumidor | Eventos |
|---|---|
| `mensajeria-catalogos` | `catalogo.actualizado` (invalida la caché de clientes) |
| `mensajeria-conversacion-habilitada` | `viaje.mensajeria_habilitada` |
| `mensajeria-conversacion-cerrada` | `viaje.cerrado` |
| `mensajeria-conversacion-solicitud` | `solicitud.creada`, `solicitud.estado_cambiado` (DEC-148) |
| `mensajeria-roles` | `rol.asignado`, `rol.revocado`, `sujeto.desactivado`, `sujeto.reactivado` (rol vigente, para validar destinos de transferencia) |
| `mensajeria-alcance` | `alcance.cambiado` |

Con `Deps.Broadcaster` se suma el consumidor de la difusión de `sesion.revocada`
(ver "Revocación de sesión"). No consume `viaje.condicion_*` (DEC-166).

## Alcance del monitoreo por cliente (DEC-149)

`monitorista`, `supervisor` y `coordinador` solo operan sobre las emergencias
de viajes de sus clientes efectivos (`mensajeria.yaml`, tracer.42); fuera de
alcance, `404`. Lo aplica la guarda `exigirAlcance` de `emergencias_api.go`
sobre la proyección `mensajeria.alcance_sujeto` (`internal/alcance`), indexada
por `idp_subject` (el `sub` del token). La alimenta el consumidor durable
`mensajeria-alcance` de `alcance.cambiado` y, con `Deps.Alcances`, la
reconstrucción por `identidad.listarAlcances` al arrancar (not-ready hasta
converger). Sin proyección, el monitoreo no ve ningún caso (falla cerrado).

## Destino de la transferencia de una solicitud (DEC-148 #74, DT-28)

En `tipo=solicitud`, `responsable_destino_id` es el **id del sujeto** en
`identidad` (el `UsuarioAdmin.id` que conoce el panel), no el `sub`. La
transferencia lo traduce a `idp_subject` leyendo `rol_sujeto` (`FOR SHARE`, en la
misma transacción que abre el reclamo) y exige `idp_subject` conocido, rol
`cotizacion` y sujeto activo; si no, `409 destino_no_es_cotizacion` (falla
cerrado, también para un `sub` pasado como destino). El reclamo del destino
guarda el `sub` en `responsable_id`. En `tipo=viaje` el destino sigue siendo el `sub`
(no se traduce ni se valida el rol), salvo que sea el id de un sujeto que no es
un `sub` conocido: `409 destino_invalido_en_viaje` sin tocar el reclamo (DEC-148
#76). Un `sub`, conocido o no, se acepta como en V1. La transferencia de
emergencias (`transferirEmergencia` y `transferirEmergenciaPorId`) aplica la misma
guarda con el mismo código, tras verificar al responsable y la versión y antes de
escribir (DEC-148 #77); su destino sigue siendo el `sub` y no se valida su rol.

## Las cuatro contabilidades (la trampa del contrato)

`internal/tipos` declara cuatro **tipos nombrados distintos** sobre `int64`,
re-exportados por alias desde el paquete raíz:

| Tipo | Qué cuenta |
|---|---|
| `SecuenciaMensaje` | orden de mensaje, monotónico por conversación |
| `VersionReclamo` | concurrencia optimista del reclamo |
| `RevisionBandeja` | revisión de la colección de bandeja |
| `RevisionEmergencia` | revisión del caso de emergencia |

El contrato genera `SecuenciaMensaje` y `VersionReclamo` como **alias de `int64`**
(`type X = int64`). Esos alias son del wire. La contabilidad interna usa tipos
**nombrados** propios para que el compilador rechace mezclarlos; no hay ninguna
función de conversión entre ellos ni hacia el `seq` de transporte de `realtime`.
La no intercambiabilidad se prueba por **compilación** en `secuencias_arch_test.go`
(bloque de asignaciones cruzadas comentado, con el error que emitiría cada una).
No hay secuencia global de `mensajeria`.

## Esquema y rol

Esquema `mensajeria`, rol `svc_mensajeria` con `USAGE` solo sobre él (ningún otro
GRANT). 22 tablas en 13 migraciones (`migrations/mensajeria/0001`–`0013`):
`conversacion`, `bandeja`, `pool_membresia`, `ruta_conversacion`, `reclamo`,
`mensaje`, `cursor_participante`, `estado_atendido`, `adjunto`, `plantilla`,
`trabajo_notificacion`, `intento_entrega`, `auditoria_mensajeria`, `emergencia`,
`reclamo_emergencia`, `nota_emergencia`, `dueno_cliente`, `actividad_ejecutivo`,
`rol_sujeto`, `alcance_sujeto`, **`outbox`** e `inbox_evento`. Cuatro
índices únicos parciales: una conversación activa por `(tenant_id, viaje_id, tipo)` (`viaje` o `solicitud`, que comparten `viaje_id`); un
reclamo activo por conversación; una ruta activa por conversación; un mensaje por
`(conversacion_id, actor_real, client_message_id)`. Privilegio mínimo en `0002`
(sin DELETE; `mensaje`/auditoría/`intento_entrega` append-only).

## Pruebas

```bash
go build ./... && go vet ./... && go test ./...
```

Las pruebas de integración se saltan sin `MENSAJERIA_TEST_DB` (DSN de una base
**efímera** con privilegios para crear roles y esquemas, `internal/dbtest`).
`secuencias_arch_test.go` prueba por compilación que las cuatro contabilidades no
se mezclan. El CI (`.github/workflows/ci.yml`, Go 1.27) corre build, vet, test y
`arch-test` (`pf-pkg-platform-go/tools/arch-test`), que verifica las aristas
salientes (`catalogos` e `identidad`). Los repos `AI27-Tech/*` son privados: en
local, `GOPRIVATE=github.com/AI27-Tech/*`.

## Pendiente por producto o plataforma

- **Proyección de membresía del pool** (`internal/pool`): sigue en stub; los
  eventos de identidad ya existen en el contrato, pero el cableado de
  `membresia.cambiada` espera definición de producto. Hoy solo se proyecta el rol
  vigente (`mensajeria-roles`). `viaje.acceso_revocado` no tiene productor.
- **Alcance de `adjuntos`** y política de visibilidad de recibos: bloqueados por
  producto.
- **Despacho externo:** la mampara vive en `internal/despacho` sin worker ni
  destinatario cliente (DEC-023).
- **Chat interno vertical (DEC-046 #3):** no se construye; sin enmienda formal.
- **Contacto del cliente por lote:** `catalogos.yaml` no lo expone; el puerto solo
  usa la lectura por lote de clientes (`listarClientes?ids=`).
- **Almacenamiento de objetos real** (API S3): pendiente de ADR 32. El bus ya
  abre según `BUS_DRIVER` (E0-T14 1a, DEC-182).

La tabla de salida se llama `outbox` (no `outbox_evento`) porque
`pf-pkg-platform-go/outbox` y su `Relay` leen esa tabla.

## Arranque

- `cmd/api` — standalone (I5), sin `core` ni bus, sin Workers().
- `cmd/mensajeria` — raíz de producción (DEC-050 #2): mismo cableado HTTP +
  `Workers()` embebidos, bus real, alcances por HTTP, verificación de token y
  revocación de sesión. Es desplegable propio: `core` ya no compone `mensajeria`
  y el `bff` la llama por HTTP (E0-T14, DEC-182). Ver "Antes de desplegar
  `cmd/mensajeria`".
- `cmd/migrate` — migraciones; lee `DB_ADMIN_URL` (credencial administrativa del
  bootstrap).

Variables: `DB_MENSAJERIA_CHAT_URL`, `DB_MENSAJERIA_DESPACHO_URL`,
`CATALOGOS_BASE_URL`, `IDENTIDAD_BASE_URL`, `IDENTIDAD_SERVICE_TOKEN` (atajo
temporal hasta las credenciales de Cognito; ver abajo), `JWKS_URL`, `JWT_AUDIENCE`,
`JWT_ISSUER`,
`HTTP_ADDR`, `SERVICE_NAME`, `HTTPS_ENABLED` (opcional, ver abajo), y las del bus (`BUS_DRIVER` y las de
`pf-pkg-platform-go/bus/driver`: `NATS_URL`, o `BUS_AWS_TEMA_AMPLIA`,
`BUS_AWS_TEMA_RESTRINGIDA`, `BUS_AWS_COLAS` y `REDIS_URL`, la difusión de
revocaciones a las réplicas).
`MENSAJERIA_DISPONIBLE_MINUTOS` es opcional (ver el final de este documento).
`JWT_ISSUER` es obligatoria, igual que en `core`: un token con otro `iss` se
rechaza (`auth.ConEmisor` de plataforma `v0.1.20`). Plataforma también rechaza el
token con `token_use` distinto de `access`, como el ID token de Cognito
(DEC-188 #2); el token sin `token_use` (Keycloak en local) pasa.

`IDENTIDAD_SERVICE_TOKEN` **no es un valor opaco**: es un JWT que `GET
/api/v1/alcances` de identidad debe aceptar, porque esa ruta va detrás del mismo
`auth.Middleware` con JWKS. Debe tener firma válida para el JWKS de identidad,
`aud` igual a la audiencia de identidad, `iss` esperado, vigencia, y el claim de
audiencia o rol que acepte `GET /api/v1/alcances`. Con un token vencido o mal
emitido identidad responde 401 y `mensajeria-alcance` queda not-ready (no hay
renovación: al vencer hay que redesplegar con otro). El arranque falla si la
variable está vacía o es solo espacios.

**HTTPS opcional (plataforma v0.1.19, DEC-186).** Con `HTTPS_ENABLED=true` el
servicio sirve HTTPS con un certificado autofirmado en memoria y TLS 1.2 como
mínimo; sin la variable (o con `false`) sirve HTTP como antes. El ALB termina TLS
con su certificado y vuelve a cifrar hacia la tarea, así que su health check va
por HTTPS sin validar el certificado (`curl -fsk https://…/ready`). Las llamadas
entre servicios van por el listener interno `:9443` del ALB, por lo que
`CATALOGOS_BASE_URL` e `IDENTIDAD_BASE_URL` deben ser `https://` al nombre de ese
listener (los configura infraestructura; el código solo toma la URL que recibe).

**Limitación conocida (JWKS):** `JWKS_URL` inalcanzable no frena el arranque ni
`/ready`. El verificador no hace fetch inicial y su fetch de claves es privado,
así que no hay un check barato; con el JWKS caído todo `/api/` responde 401 y
`/ready` sigue verde. Quien monte el ALB debe saberlo. Se cierra cuando
`platform-go` exponga un check de claves.

## Revocación de sesión (E0-T14 1b, ADR 26)

Cada réplica de `cmd/mensajeria` aplica la revocación sin consultar a identidad
en cada petición. **La promesa tiene condiciones:** una sesión revocada se rechaza
en todas las réplicas en menos de 30 s (ADR 26 §6; medido ~0,1 s en local)
**solo si** el canal de difusión (Redis) estuvo conectado desde que la réplica
arrancó hasta la revocación, y la sesión revocada sigue en el snapshot de
identidad. Un corte de Redis pierde las revocaciones publicadas durante el corte
(ver «Límites conocidos» abajo, primero).

1. **Evento a difusión.** El reemisor (consumidor durable
   `mensajeria-reemisor-broadcast`, tipo `sesion.revocada`, superficie amplia)
   convierte el evento en difusión por Redis. Con N réplicas compiten por la
   misma cola: una reemite y la difusión llega a todas. El nombre **difiere** del
   que tuvo en `core` (`reemisor-broadcast`), de cuando `core` componía
   mensajeria; ya no la compone, pero una cola no puede leerse desde dos
   desplegables y el nombre se conserva. Un latido cada 5 s mantiene la
   señal de frescura.
2. **Proyección por réplica** (`internal/revocacion`): tombstones en memoria
   alimentados por la difusión. `auth.Middleware` la consulta y responde 401
   «sesión revocada».
3. **Snapshot al arrancar** (`listarRevocadas`, paginado). `/ready` es 503 con
   `mensajeria-revocacion` en falla (con la causa, sin URL) hasta converger. Si
   falla, reintenta con backoff exponencial con jitter (2 s, 4 s, … tope 30 s) y
   deja un `warn` por intento con la causa (sin URL ni token). Si la suscripción
   al canal muere mientras tanto, el worker termina con ese error. Cancelar el
   contexto corta el reintento.
4. **Canal obsoleto o réplica nueva.** Una réplica no es fresca hasta recibir su
   primera señal del canal (el latido llega cada 5 s), y deja de serlo tras más de
   15 s sin señal. Mientras no es fresca, cada petición con sesión no marcada
   consulta `obtenerSesion`; si identidad no responde, se rechaza (fail-closed).
   Esto cubre solo hasta el primer latido (≤ 5 s); lo que impide que una réplica
   sin snapshot reciba tráfico es `/ready`, que sigue en 503 hasta converger.
   `/ready` espera la primera suscripción de Redis (plataforma v0.1.18); ya
   convergida, un corte de Redis no la pone en 503 y la degradación la cubre este
   fallback por frescura de 15 s (ADR 26 §5), no el balanceador.
5. **Sin Broadcaster no arranca**: el cmd falla si el bus no entrega difusión, y
   `mensajeria.New` devuelve error si recibe `Deps.Broadcaster` sin
   `Deps.Revocacion` (sin fallback la proyección fallaría abierta con el canal
   obsoleto).

Camino del evento: outbox, SNS, SQS, reemisor, Redis y proyección; ~0,1 s medido
en local con moto y Redis. La suscripción al canal se **lanza** antes del
snapshot, pero nada confirma que esté activa: eso mitiga la ventana entre
snapshot y canal, no la cierra.

### Límites conocidos

Ninguno de estos se resuelve en este PR. Los tres primeros son los mismos que
tienen `operacion` y `bff` y se atienden en plataforma.

1. **Sin catch-up tras un corte de Redis.** La difusión es efímera. Una sesión
   revocada mientras la réplica no recibía el canal queda sin tombstone en esa
   réplica: con un corte menor a 15 s ni siquiera hay fallback; con uno mayor el
   fallback solo cubre las peticiones durante el corte. Cuando el canal vuelve, el
   latido restablece la frescura y **esa sesión se acepta otra vez hasta que expire
   su JWT**, o hasta reiniciar la réplica (el snapshot la trae). Solo `alcance`
   hace catch-up por cursor; la revocación no.
2. **404 de `obtenerSesion` permite** (igual que `realtime`). Es seguro mientras
   identidad no borre sesiones revocadas antes de que expire el JWT que las porta.
   Hoy se cumple: `identidad.sesion` es tombstone de retención larga, sin DELETE
   ni purga en V1 (`0002_grants.sql`, ADR 26 §4). Si identidad introduce purga,
   hay que revisar este punto.
3. **Tokens sin `sesion_id` no se revisan.** `auth.Middleware` (plataforma) solo
   llama al checker si el claim viene. Los tokens de usuario que emite identidad
   lo traen; un token de otro origen sin el claim pasa sin consulta.
4. **El fallback no tiene caché ni singleflight** y no guarda tombstone cuando
   identidad confirma una revocación: con el canal obsoleto, cada petición de cada
   réplica llama a identidad (hasta 2 s) y una caída de Redis se convierte en
   carga sobre identidad. Mejora pendiente: marcar en positivo y un caché corto
   de «vigente».
5. **Los tombstones no se purgan** al pasar su `expira_en`; la expiración del JWT
   los vuelve inocuos y la memoria crece con las revocaciones de la vida del
   proceso.
6. **`mensajeria-alcance` no reintenta su snapshot.** Con identidad caída al
   arrancar, el pod queda en 503 por ese worker hasta reiniciar; el reintento de
   revocación no cambia ese resultado.
7. **El latido prueba que Redis entrega, no que el reemisor consuma de SQS.** Si
   la cola se atrasa o caen todos los reemisores, la proyección se ve fresca y las
   revocaciones no llegan. Falta una alerta sobre la antigüedad de la cola.
8. `listarAlcances` envuelve el error de red con la URL (previo a este PR), y esa
   causa también sale en `/ready`.

### Prueba de extremo a extremo

`test/e2e/revocacion/` (módulo aparte, no entra a `go test ./...`): dos réplicas
del binario real contra moto, Redis y Postgres. Ver su README.

## Antes de desplegar `cmd/mensajeria`

Ya no falta: bus real, alcances, verificación de token (firma, `aud`, `iss`),
revocación de sesión (con las condiciones y límites de arriba) y el paso 2 de
E0-T14 (`core` ya no compone `mensajeria`; el `bff` la llama por HTTP con
`MENSAJERIA_BASE_URL`). Sigue faltando:

- **Token de servicio real.** `IDENTIDAD_SERVICE_TOKEN` es estático y vence;
  `listarAlcances`, `listarRevocadas` y `obtenerSesion` lo exigen. Reemplazar por
  client credentials de Cognito (E0-T11 y E4).
- **Infraestructura del bus** (Daniel): la cola `mensajeria-reemisor-broadcast`
  con su DLQ, suscrita a `sesion.revocada` en el tema amplio, **y su entrada en
  `BUS_AWS_COLAS`** (con `aws`, sin esa clave el arranque falla con «sin cola o
  DLQ configuradas para el consumidor»); `REDIS_URL` (sin ella, `BUS_DRIVER=aws`
  no abre). Con `BUS_DRIVER=nats` la difusión va por NATS y no hay `REDIS_URL`.
- **Rutas de identidad solo internas** (E0-T15) y `emergencia.liberada` en el
  contrato, ver el CHANGELOG.

`MENSAJERIA_DISPONIBLE_MINUTOS` (opcional, 30 por defecto) es *N* de DEC-128:
minutos sin actividad tras los que el dueño de un cliente deja de estar
disponible.
