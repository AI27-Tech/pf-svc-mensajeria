# pf-svc-mensajeria

Módulo de la **conversación de negocio** entre el cliente y AI27: su enrutamiento
a una bandeja compartida, el reclamo que autoriza a responder, el orden canónico
de sus mensajes, su auditoría, y la mampara de despacho a proveedores externos
(`docs/arquitectura/services/mensajeria.md` (a)). Capa de soporte; vive en su
**propio deployable** `mensajeria` por aislamiento de falla frente a proveedores
externos (ADR 17/29, DEC-050), no por volumen.

Esto es **scaffolding** (prompt `.scratch/backend-services-scaffold/07-mensajeria.md`,
DEC-050/DEC-089). La estructura, la migración, la superficie pública, las dos
raíces y los dos caminos calientes que el prompt exige con lógica mínima existen;
el resto de la lógica de dominio todavía no.

Idioma: prosa, comentarios y commits en español (México); identificadores en
inglés salvo sustantivos de dominio (`naming-conventions.md`, DEC-024).

## Superficie pública (`mensajeria.go`)

- `New(Pools, Deps)` — recibe **dos pools del mismo rol `svc_mensajeria`**: `Chat`
  (ruta de conversación) y `Despacho` (mampara, presupuesto propio).
- `Routes(mux)` — hoy no monta rutas (ver "Rutas").
- `Workers()` — en V1 devuelve el **publicador de outbox** (relay) cuando hay bus.
- **Sin `Consultas()`**: la única arista entrante (`bff → mensajeria`) es siempre
  HTTP (00, 05, 09), no hay consumidor en proceso. Interpretación registrada para
  que `00` la precise.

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
| `RevisionEmergencia` | revisión del caso de emergencia (stub de `tracer.9`) |

El contrato genera `SecuenciaMensaje` y `VersionReclamo` como **alias de `int64`**
(`type X = int64`). Esos alias son del wire. La contabilidad interna usa tipos
**nombrados** propios para que el compilador rechace mezclarlos; no hay ninguna
función de conversión entre ellos ni hacia el `seq` de transporte de `realtime`.
La no intercambiabilidad se prueba por **compilación** en `secuencias_arch_test.go`
(bloque de asignaciones cruzadas comentado, con el error que emitiría cada una).
No hay secuencia global de `mensajeria`.

## Esquema y rol

Esquema `mensajeria`, rol `svc_mensajeria` con `USAGE` solo sobre él (ningún otro
GRANT). 15 tablas: `conversacion`, `bandeja`, `pool_membresia`,
`ruta_conversacion`, `reclamo`, `mensaje`, `cursor_participante`,
`estado_atendido`, `adjunto`, `plantilla`, `trabajo_notificacion`,
`intento_entrega`, `auditoria_mensajeria`, **`outbox`** e `inbox_evento`. Cuatro
índices únicos parciales: una conversación activa por `(tenant_id, viaje_id, tipo)` (`viaje` o `solicitud`, que comparten `viaje_id`); un
reclamo activo por conversación; una ruta activa por conversación; un mensaje por
`(conversacion_id, actor_real, client_message_id)`. Privilegio mínimo en `0002`
(sin DELETE; `mensaje`/auditoría/`intento_entrega` append-only).

## Las dos pruebas del prompt (comportamiento, contra Postgres)

- `internal/conversacion` — enviar escribe `mensaje` + su fila de `outbox` en la
  **misma transacción**; reintento por `client_message_id` devuelve el original,
  no crea un segundo mensaje ni evento.
- `internal/reclamos` — dos reclamos concurrentes con la misma versión esperada
  producen **un ganador y un conflicto de versión** para el perdedor.

Ambas se saltan sin `MENSAJERIA_TEST_DB`; en este entorno se ejecutaron contra
Postgres local y pasaron.

## Lo que queda como STUB por depender de `tracer.9` (DEC-089)

- **Emergencia (M9)** — `internal/emergencias/doc.go`: sin tablas, sin rutas, sin
  eventos. La familia versionada de emergencia no está en `tracer.7`.
  `RevisionEmergencia` ya existe como tipo no intercambiable.
- **Catch-up de bandeja (M3)** — `internal/bandejas/doc.go`: sin rutas de
  bootstrap/catch-up ni `409 stream_resync_required`.

Bloqueados por producto (no por `tracer.9`): `internal/pool`; alcance de
`adjuntos` (MSG-REC §13); política de visibilidad de recibos (Addendum §8).
El vínculo `Ejecutivo`↔`cliente` ya está definido (DEC-103, DEC-128) y vive en
`internal/vinculo`. Despacho externo sin worker ni destinatario
cliente (DEC-023).

## Brechas y contradicciones encontradas (reportadas, no resueltas)

1. **Tabla `outbox` vs `outbox_evento`.** El prompt lista la tabla de salida como
   `outbox_evento`, pero `pf-pkg-platform-go/outbox` (`OutboxDDL` y el `Relay`)
   leen una tabla llamada `outbox`. Para que el relay compartido funcione sin
   forkearlo, la migración la nombra `outbox`. Discrepancia de nombre con el
   prompt; la 15.ª tabla `inbox_evento` sí coincide.
2. **M6 presente, no ausente.** La tabla del prompt da por ausentes
   `sujeto.desactivado`/`rol.asignado`/`rol.revocado`; en `tracer.7` SÍ existen
   (`eventosv1`). `membresia.cambiada` también está en la familia restringida. El
   consumidor de identidad no se abre todavía por el pendiente de producto, no por
   el contrato.
3. **C-cat parcial.** `catalogos.yaml` de `tracer.7` SÍ expone la lectura por lote
   de clientes (`listarClientes?ids=`), que es lo que usa el puerto. NO expone
   "datos de contacto" por lote (no hay operación ni schema): la caché de contacto
   queda bloqueada; el puerto no la inventa.
4. **`INVENTARIO.md` vs `mensajeria.md` (g).** El inventario atribuye a
   `mensajeria` consumir `viaje.estado_cambiado/.asignado/.reasignado/.condicion_*`,
   que `(g)` no lista; y omite a `mensajeria` en `catalogo.actualizado`. No se crea
   efecto para los primeros; ambas quedan para reconciliar el inventario.
5. **Cliente TS `pf-web-frontend-client/.../conversaciones.ts`** tiene wire propio
   sin contrato (`seq`/`enviado_en`/`idempotencyKey`). No es fuente; deberá
   alinearse a `mensajeria.yaml`.
6. **Chat interno vertical (DEC-046 #3)** sin enmienda formal: no se construye (ni
   paquete, ni tabla, ni ruta, ni evento). Bloqueo de documentación.
7. **`mensajeria.md` (l) desactualizado** (fila ADR 23) y **`09-composicion...`**
   aún ubica `cmd/mensajeria` en `pf-backend`: prevalece DEC-050 #2 (vive aquí).

## Pendiente de ADR 32 (on-premise)

Almacenamiento de objetos real (API S3). El bus ya no está en espera:
`cmd/mensajeria` abre el transporte según `BUS_DRIVER` (E0-T14 1a, DEC-182).

## Arranque

- `cmd/api` — standalone (I5), sin `core` ni bus, sin Workers().
- `cmd/mensajeria` — raíz de producción (DEC-050 #2): mismo cableado HTTP +
  `Workers()` embebidos, bus real, alcances por HTTP y verificación de token.
  **No desplegar hasta E0-T14 1b** (sin revocación de sesión).

Variables: `DB_MENSAJERIA_CHAT_URL`, `DB_MENSAJERIA_DESPACHO_URL`,
`CATALOGOS_BASE_URL`, `IDENTIDAD_BASE_URL`, `IDENTIDAD_SERVICE_TOKEN` (atajo
temporal hasta las credenciales de Cognito; ver abajo), `JWKS_URL`, `JWT_AUDIENCE`,
`JWT_ISSUER`,
`HTTP_ADDR`, `SERVICE_NAME`, y las del bus (`BUS_DRIVER` y las de
`pf-pkg-platform-go/bus/driver`: `NATS_URL`, o `BUS_AWS_TEMA_AMPLIA`,
`BUS_AWS_TEMA_RESTRINGIDA`, `BUS_AWS_COLAS` y `REDIS_URL`, la difusión de
revocaciones a las réplicas).
`JWT_ISSUER` es obligatoria, igual que en `core`: un token con otro `iss` se
rechaza (el verificador de plataforma no lo valida; la guarda vive en
`verificadorConEmisor`).

`IDENTIDAD_SERVICE_TOKEN` **no es un valor opaco**: es un JWT que `GET
/api/v1/alcances` de identidad debe aceptar, porque esa ruta va detrás del mismo
`auth.Middleware` con JWKS. Debe tener firma válida para el JWKS de identidad,
`aud` igual a la audiencia de identidad, `iss` esperado, vigencia, y el claim de
audiencia o rol que acepte `GET /api/v1/alcances`. Con un token vencido o mal
emitido identidad responde 401 y `mensajeria-alcance` queda not-ready (no hay
renovación: al vencer hay que redesplegar con otro). El arranque falla si la
variable está vacía o es solo espacios.

**Limitación conocida (JWKS):** `JWKS_URL` inalcanzable no frena el arranque ni
`/ready`. El verificador no hace fetch inicial y su fetch de claves es privado,
así que no hay un check barato; con el JWKS caído todo `/api/` responde 401 y
`/ready` sigue verde. Quien monte el ALB debe saberlo. Se cierra cuando
`platform-go` exponga un check de claves.

## Revocación de sesión (E0-T14 1b, ADR 26)

Cada réplica de `cmd/mensajeria` aplica la revocación sin consultar a identidad
en cada petición:

1. **Evento a difusión.** El reemisor (consumidor durable
   `mensajeria-reemisor-broadcast`, tipo `sesion.revocada`, superficie amplia)
   convierte el evento en difusión por Redis. Con N réplicas compiten por la
   misma cola: una reemite y la difusión llega a todas. El nombre **difiere** del
   de `core` (`reemisor-broadcast`) porque `core` aún compone mensajeria y una
   cola no puede leerse desde dos desplegables. Un latido cada 5 s mantiene la
   señal de frescura.
2. **Proyección por réplica** (`internal/revocacion`): tombstones en memoria
   alimentados por la difusión. `auth.Middleware` la consulta y responde 401
   «sesión revocada».
3. **Snapshot al arrancar** (`listarRevocadas`, paginado). `/ready` es 503 con
   `mensajeria-revocacion` en falla (con la causa, sin URL) hasta converger;
   reintenta cada 2 s.
4. **Canal obsoleto.** Con más de 15 s sin señal del canal, cada petición con
   sesión no marcada consulta `obtenerSesion`; si identidad no responde, se
   rechaza (fail-closed).
5. **Sin Broadcaster no arranca**: el cmd falla si el bus no entrega difusión.

Corte esperado: el evento viaja outbox, SNS, SQS, reemisor, Redis y proyección;
medido en local con moto y Redis en ~0,1 s (límite de ADR 26: 30 s). Limitaciones
conocidas, heredadas del patrón de `operacion` y `bff`: sin catch-up por cursor
tras el snapshot (la ventana se mitiga arrancando la suscripción antes del
snapshot) y los tombstones no se purgan al pasar su `expira_en`.

## Antes de desplegar `cmd/mensajeria`

Ya no falta: bus real, alcances, verificación de token (firma, `aud`, `iss`) y
revocación de sesión con corte ≤ 30 s. Sigue faltando:

- **Token de servicio real.** `IDENTIDAD_SERVICE_TOKEN` es estático y vence;
  `listarAlcances`, `listarRevocadas` y `obtenerSesion` lo exigen. Reemplazar por
  client credentials de Cognito (E0-T11 y E4).
- **Paso 2 de E0-T14:** `core` deja de componer mensajeria (módulo, workers y
  pool `svc_mensajeria`). Mientras `core` la componga, dos relays de outbox y dos
  juegos de consumidores leerían las mismas colas.
- **Infraestructura del bus** (Daniel): la cola `mensajeria-reemisor-broadcast`
  con su DLQ, suscrita a `sesion.revocada` en el tema amplio; `REDIS_URL`.
- **Rutas de identidad solo internas** (E0-T15) y `emergencia.liberada` en el
  contrato, ver el CHANGELOG.

`MENSAJERIA_DISPONIBLE_MINUTOS` (opcional, 30 por defecto) es *N* de DEC-128:
minutos sin actividad tras los que el dueño de un cliente deja de estar
disponible.
