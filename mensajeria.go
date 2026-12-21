// Package mensajeria es dueño de la conversación de negocio entre el cliente y
// AI27 —su enrutamiento a una bandeja, el reclamo que autoriza a responder, el
// orden canónico de sus mensajes y su auditoría— y del despacho de
// notificaciones a proveedores externos (mensajeria.md (a)). La comunicación NO
// es un chat con un operador nombrado: es una conversación con una bandeja
// compartida atendida por un pool de Ejecutivos (DEC-046); operacion NO asigna
// al ejecutivo de chat.
//
// Capa de soporte. Vive en su PROPIO deployable `mensajeria` por aislamiento de
// falla frente a proveedores externos (mensajeria.md (d), (k); ADR 17), no por
// volumen. Su eje de escalamiento son notificaciones/hora y conversaciones
// activas, no conexiones abiertas (eso es realtime).
//
// Aristas síncronas salientes, ambas HTTP (00, tabla de servicios): a catalogos
// (lectura por lote de clientes, mensajeria.md (f)) y la restringida a identidad
// para revocación (DEC-051) y el snapshot de alcances (DEC-149 #20). NO llama a
// operacion, identidad ni realtime en la ruta caliente: el ciclo de vida llega
// por evento y los sobres salen por outbox. Arista entrante: solo bff, siempre HTTP (su adaptador vive en pf-svc-bff).
//
// Dos pools del MISMO rol svc_mensajeria (mensajeria.md (d), (k); MSG-REC §6.2):
// uno para la ruta de chat y otro, con presupuesto propio, para el despacho
// externo (la mampara). Ninguno abre conexión hacia otro esquema (I1).
//
// Scaffolding inicial: la estructura y el cableado existen; la lógica de negocio
// real todavía no, salvo los dos caminos que el prompt 07 exige con lógica
// mínima (envío idempotente + outbox en una tx; reclamo con conflicto de
// versión). Varias superficies están bloqueadas por brechas de contrato o de
// producto (ver README): emergencia (M9) y catch-up de bandeja (M3) esperan
// tracer.9; el vínculo Ejecutivo↔cliente vive en internal/vinculo (DEC-128).
package mensajeria

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/AI27-Tech/pf-pkg-platform-go/auth"
	"github.com/AI27-Tech/pf-pkg-platform-go/bus"
	"github.com/AI27-Tech/pf-pkg-platform-go/outbox"
	"github.com/AI27-Tech/pf-pkg-platform-go/pgxpool"
	"github.com/AI27-Tech/pf-pkg-platform-go/worker"
	bandejashttp "github.com/AI27-Tech/pf-svc-mensajeria/adapters/http/bandejas"
	convhttp "github.com/AI27-Tech/pf-svc-mensajeria/adapters/http/conversacion"
	emerhttp "github.com/AI27-Tech/pf-svc-mensajeria/adapters/http/emergencias"
	"github.com/AI27-Tech/pf-svc-mensajeria/internal/alcance"
	"github.com/AI27-Tech/pf-svc-mensajeria/internal/auditoria"
	"github.com/AI27-Tech/pf-svc-mensajeria/internal/autorizacion"
	"github.com/AI27-Tech/pf-svc-mensajeria/internal/bandejas"
	"github.com/AI27-Tech/pf-svc-mensajeria/internal/catalogoscache"
	"github.com/AI27-Tech/pf-svc-mensajeria/internal/consumidores"
	"github.com/AI27-Tech/pf-svc-mensajeria/internal/conversacion"
	"github.com/AI27-Tech/pf-svc-mensajeria/internal/emergencias"
	"github.com/AI27-Tech/pf-svc-mensajeria/internal/pool"
	"github.com/AI27-Tech/pf-svc-mensajeria/internal/reclamos"
	"github.com/AI27-Tech/pf-svc-mensajeria/internal/revocacion"
	"github.com/AI27-Tech/pf-svc-mensajeria/internal/vinculo"
)

// Pools agrupa los pools por rol que el módulo necesita. mensajeria usa UN solo
// esquema y UN solo rol (svc_mensajeria), pero DOS pools de ese mismo rol: Chat
// para la ruta de conversación y Despacho para la mampara de notificaciones, con
// presupuestos separados (mensajeria.md (d), (k)). Nunca comparte pool entre
// roles ni abre conexión a otro esquema (00 regla 4, I1).
type Pools struct {
	// Chat es el pool de la ruta de conversación (envío, reclamo, lectura).
	Chat *pgxpool.Pool
	// Despacho es el pool de la mampara de despacho externo, con su propio
	// presupuesto. En V1 no hay worker de despacho (DEC-023), pero el pool se
	// recibe por separado para que la separación de presupuesto sea real desde el
	// scaffold.
	Despacho *pgxpool.Pool
}

// Deps agrupa los puertos de salida que la raíz resuelve por el consumidor.
type Deps struct {
	// Catalogos es la arista HTTP a catalogos (lectura por lote de clientes).
	// Puede ser nil en el esqueleto; sin ella la caché de cliente queda sin
	// resolver.
	Catalogos CatalogosLector
	// Revocacion es la arista restringida a identidad (DEC-051). Opcional en el
	// esqueleto, pero New la exige si hay Broadcaster.
	Revocacion RevocacionPort
	// Broadcaster es la difusión de sesion.revocada a todas las réplicas (ADR 26
	// §3). Con él, el módulo construye la proyección de tombstones, su consumidor,
	// la precarga por snapshot y el fallback a identidad; por eso exige
	// Revocacion (New devuelve error si falta). Revocacion() la expone al
	// middleware de la raíz. Nil: sin revocación.
	Broadcaster bus.Broadcaster
	// Alcances es listarAlcances de identidad (DEC-149 #20): reconstruye al
	// arrancar la proyección de alcance.cambiado. Solo se usa con Subscriber.
	// Sin ella el consumidor arranca sin snapshot; sin Subscriber no hay
	// proyección viva y monitorista, supervisor y coordinador no operan sobre
	// ninguna emergencia del viaje (falla cerrado, 404).
	Alcances Alcances
	// Publisher es el transporte del bus para el relay de outbox. Nil en arranque
	// standalone sin bus: en ese caso Workers() no arranca el relay.
	Publisher bus.Publisher
	// Subscriber es el bus durable del que mensajeria consume (viaje.*,
	// sesion.revocada, eventos de identidad). Nil sin bus: Workers() no arranca
	// consumidores.
	Subscriber bus.Subscriber
	// VentanaDisponible es N (DEC-128): un Ejecutivo sin actividad en mensajeria
	// durante más de N deja de estar disponible y sus clientes vuelven al pool.
	// Cero vale 30 minutos (vinculo.VentanaPorDefecto).
	VentanaDisponible time.Duration
}

// Module es la instancia construida del módulo mensajeria.
type Module struct {
	pools                Pools
	deps                 Deps
	conversacion         *conversacion.Servicio
	reclamos             *reclamos.Servicio
	autz                 *autorizacion.Servicio
	bandejas             *bandejas.Servicio
	emergencias          *emergencias.Servicio
	auditoria            *auditoria.Servicio
	relayOutbox          worker.Worker // nil sin Publisher (standalone sin bus)
	revocacion           *revocacion.Proyeccion
	consumidorRevocacion worker.Worker
	// consumidorCatalogos es el worker durable de catalogo.actualizado que
	// invalida la caché en proceso de clientes (E5-T5). nil sin Subscriber+Catalogos.
	consumidorCatalogos worker.Worker
	// consumidorHabilitada y consumidorCerrado son los workers durables del ciclo
	// de vida de la conversación por evento del viaje (E3-T1): crear al recibir
	// viaje.mensajeria_habilitada y fijar la ventana al recibir viaje.cerrado. nil
	// sin Subscriber.
	consumidorHabilitada worker.Worker
	consumidorCerrado    worker.Worker
	// consumidorSolicitud es el worker durable de la conversación de la solicitud
	// (solicitud.creada y solicitud.estado_cambiado). nil sin Subscriber.
	consumidorSolicitud worker.Worker
	// consumidorRoles es el worker durable que proyecta el rol vigente de cada
	// sujeto (rol.asignado, rol.revocado, sujeto.desactivado, sujeto.reactivado),
	// con el que se valida el destino de una transferencia en la solicitud. nil sin
	// Subscriber.
	consumidorRoles worker.Worker
	// alcance es la proyección de alcance.cambiado (sujeto → clientes efectivos,
	// DEC-149) en mensajeria.alcance_sujeto. La lee la guarda de alcance de las
	// emergencias del viaje; la escribe consumidorAlcance. Siempre existe: sin
	// consumidor queda vacía.
	alcance *alcance.Proyeccion
	// consumidorAlcance es el worker durable de alcance.cambiado, envuelto por la
	// reconstrucción con listarAlcances si hay Deps.Alcances. nil sin Subscriber.
	consumidorAlcance worker.Worker
}

// New recibe los dos pools de svc_mensajeria y los puertos ya resueltos. No lee
// entorno (00 regla 4): la raíz cablea todo. Construye los servicios de los dos
// caminos calientes sobre el pool de chat y, si Deps.Publisher está presente,
// arma el relay de outbox sobre el pool/rol svc_mensajeria para que Workers() lo
// devuelva.
func New(p Pools, d Deps) (*Module, error) {
	m := &Module{pools: p, deps: d}

	pub := outbox.NewPublisher()
	m.conversacion = conversacion.NewServicio(p.Chat, pub)
	m.reclamos = reclamos.NewServicio(p.Chat, pub)
	m.autz = autorizacion.NewServicio(p.Chat)
	m.bandejas = bandejas.NewServicio(p.Chat)
	m.emergencias = emergencias.NewServicio(p.Chat, pub)
	m.auditoria = auditoria.NewServicio(p.Chat)
	m.alcance = alcance.NuevaProyeccion(p.Chat)
	ventana := vinculo.Ventana(d.VentanaDisponible)
	m.conversacion.Ventana, m.reclamos.Ventana, m.bandejas.Ventana = ventana, ventana, ventana
	m.autz.Ventana = ventana

	if d.Publisher != nil {
		// Relay de outbox sobre el pool/rol svc_mensajeria (chat). Publica el
		// sobre de dominio; marca publicado tras el acuse del broker (ADR 29).
		m.relayOutbox = outbox.NewRelay("outbox-relay:mensajeria", p.Chat, d.Publisher, outbox.RelayOpciones{})
	}

	// Caché de clientes + su consumidor de invalidación (E5-T5): solo con
	// Subscriber y con un puerto Catalogos que envolver. Se envuelve el Catalogos
	// inyectado con la caché en proceso y se guarda de vuelta en deps, de modo que
	// toda lectura por m.deps.Catalogos use la MISMA instancia que el consumidor
	// invalida. Sin Subscriber no se cachea: sin bus no hay evento que invalide y
	// una caché sin invalidación solo acumularía obsolescencia.
	if d.Subscriber != nil && d.Catalogos != nil {
		cache := catalogoscache.Nueva(d.Catalogos, 0) // 0 ⇒ TTL por defecto
		m.deps.Catalogos = cache
		cons := consumidores.NuevoConsumidorCatalogo(cache)
		handler := func(ctx context.Context, s bus.Sobre) error {
			return cons.Procesar(ctx, s)
		}
		w, err := d.Subscriber.Subscribe(
			"mensajeria-catalogos",
			bus.SensibilidadAmplia,
			[]string{consumidores.TipoCatalogoActualizado},
			handler,
		)
		if err != nil {
			return nil, err
		}
		m.consumidorCatalogos = w
	}

	// Ciclo de vida de la conversación dirigido por eventos del viaje (E3-T1),
	// sobre el servicio de conversación (mismo m.conversacion que el envío). Dos
	// consumidores durables sobre la superficie amplia: viaje.mensajeria_habilitada
	// crea la conversación; viaje.cerrado fija su ventana de escritura. Idempotencia
	// durable (índice único / UPDATE convergente), sin inbox_evento (DEC-067). Solo
	// con Subscriber.
	if d.Subscriber != nil {
		consHab := consumidores.NuevoConsumidorHabilitada(m.conversacion)
		wHab, err := d.Subscriber.Subscribe(
			"mensajeria-conversacion-habilitada",
			bus.SensibilidadAmplia,
			[]string{consumidores.TipoViajeMensajeriaHabilitada},
			func(ctx context.Context, s bus.Sobre) error { return consHab.Procesar(ctx, s) },
		)
		if err != nil {
			return nil, err
		}
		m.consumidorHabilitada = wHab

		consCer := consumidores.NuevoConsumidorCerrado(m.conversacion)
		wCer, err := d.Subscriber.Subscribe(
			"mensajeria-conversacion-cerrada",
			bus.SensibilidadAmplia,
			[]string{consumidores.TipoViajeCerrado},
			func(ctx context.Context, s bus.Sobre) error { return consCer.Procesar(ctx, s) },
		)
		if err != nil {
			return nil, err
		}
		m.consumidorCerrado = wCer

		// Conversación de la solicitud (DEC-148 #5, #30, #48): los dos eventos en
		// una sola suscripción para conservar el orden por solicitud_id.
		consSol := consumidores.NuevoConsumidorSolicitud(m.conversacion)
		wSol, err := d.Subscriber.Subscribe(
			"mensajeria-conversacion-solicitud",
			bus.SensibilidadAmplia,
			consumidores.TiposSolicitud,
			consSol.Procesar,
		)
		if err != nil {
			return nil, err
		}
		m.consumidorSolicitud = wSol

		// Rol vigente de cada sujeto, para validar que el destino de una
		// transferencia en la solicitud es `cotizacion` (DEC-148 #31).
		consRol := pool.NuevoConsumidorRoles(p.Chat)
		wRol, err := d.Subscriber.Subscribe(
			"mensajeria-roles",
			bus.SensibilidadAmplia,
			pool.TiposRol,
			consRol.Procesar,
		)
		if err != nil {
			return nil, err
		}
		m.consumidorRoles = wRol

		// Consumidor durable de alcance.cambiado (DEC-149 #20): mantiene la
		// proyección en Postgres, compartida por las réplicas. Con Alcances, la
		// reconstrucción por snapshot + cursor lo envuelve y deja la réplica
		// not-ready hasta converger (patrón ADR 26 §4).
		consAlc := alcance.NuevoConsumidor(m.alcance)
		wAlc, err := d.Subscriber.Subscribe(
			"mensajeria-alcance",
			bus.SensibilidadAmplia,
			[]string{alcance.TipoAlcanceCambiado},
			consAlc.Procesar,
		)
		if err != nil {
			return nil, err
		}
		if d.Alcances != nil {
			wAlc = alcance.NuevoReconstructor(wAlc, d.Alcances, m.alcance)
		}
		m.consumidorAlcance = wAlc
	}

	// Proyección de tombstones y su consumidor de la difusión (ADR 26 §3), con
	// el fallback a identidad (§5) y la precarga por snapshot, not-ready hasta
	// converger (§4).
	if d.Broadcaster != nil {
		// Sin Revocacion no hay fallback ni snapshot: con el canal obsoleto la
		// proyección aceptaría tokens revocados (falla abierto). No se permite.
		if d.Revocacion == nil {
			return nil, errors.New("mensajeria: Deps.Broadcaster exige Deps.Revocacion (sin él, la revocación falla abierto con el canal obsoleto)")
		}
		consulta := revocacion.Consulta(d.Revocacion)
		m.revocacion = revocacion.NuevaProyeccion(time.Now, consulta)
		cons, err := revocacion.NuevoConsumidor(d.Broadcaster, m.revocacion)
		if err != nil {
			return nil, err
		}
		m.consumidorRevocacion = revocacion.NuevoReconstructor(cons, consulta, m.revocacion)
	}

	return m, nil
}

// Routes monta las rutas HTTP del módulo bajo /api/v1/... en el mux dado.
//
// Monta ReclamarConversacion y EnviarMensaje sobre internal/reclamos e
// internal/conversacion, detrás de la guarda de internal/autorizacion (DEC-097).
// El bff antepone auth.Middleware, así que los claims llegan en el contexto. El
// alias_mostrado del mensaje se resuelve en el handler desde el cliente de la
// conversación (Opción 2, DEC-097 forma 1); el dominio no llama a catalogos.
// Atendida, recibos y la auditoría de la conversación (E3-T6) van en el mismo
// juego de handlers de conversación.
//
// Emergencia (M9) se monta desde tracer.17 (DEC-100): la familia
// /api/v1/viajes/{id}/emergencias y, desde tracer.34, la bandeja de Reacción y
// las acciones por id del caso, todas sobre la superficie Emergencias(). El
// catch-up de bandeja (M3) ya entró en tracer.14.
func (m *Module) Routes(mux *http.ServeMux) {
	m.handlersConversacion().Montar(mux)
	m.handlersBandeja().Montar(mux)

	emerhttp.Handlers{API: m.Emergencias()}.Montar(mux)
}

// Workers devuelve los workers embebidos del módulo (ADR 29 §6), cada uno con el
// rol y pool de svc_mensajeria. La raíz de producción (cmd/mensajeria) decide
// arrancarlos; cmd/api (standalone) no.
//
// En V1 devuelve, cuando la raíz inyectó el bus:
//   - el publicador de outbox (relay), presente si hay Deps.Publisher;
//   - el consumidor durable de catalogo.actualizado (invalida caché de clientes);
//   - los dos consumidores durables del ciclo de vida de la conversación por
//     evento del viaje (E3-T1): viaje.mensajeria_habilitada y viaje.cerrado;
//   - el consumidor durable de la conversación de la solicitud
//     (solicitud.creada y solicitud.estado_cambiado, DEC-148);
//   - el consumidor durable del rol vigente de cada sujeto (rol.asignado,
//     rol.revocado, sujeto.desactivado, sujeto.reactivado), para validar el
//     destino de una transferencia de la solicitud (DEC-148 #31);
//   - el consumidor durable de alcance.cambiado (DEC-149 #20), envuelto por la
//     reconstrucción con listarAlcances si hay Deps.Alcances: su Ready es
//     not-ready hasta converger (worker alcance.NombreWorker);
//   - con Deps.Broadcaster, el consumidor de la difusión de sesion.revocada
//     (worker revocacion.NombreWorker), envuelto por la precarga del snapshot. El reemisor y el latido los arranca la raíz.
//
// Pendiente de cableado: los eventos de identidad para la proyección de
// membresía, y viaje.acceso_revocado (su productor no existe en
// operacion todavía; E3-T1 lo marca bloqueado).
//
// NO devuelve worker de despacho externo (DEC-023 #2): la mampara existe en
// internal/despacho sin worker activo ni destinatario cliente.
func (m *Module) Workers() []worker.Worker {
	var ws []worker.Worker
	if m.relayOutbox != nil {
		ws = append(ws, m.relayOutbox)
	}
	if m.consumidorCatalogos != nil {
		ws = append(ws, m.consumidorCatalogos)
	}
	if m.consumidorHabilitada != nil {
		ws = append(ws, m.consumidorHabilitada)
	}
	if m.consumidorCerrado != nil {
		ws = append(ws, m.consumidorCerrado)
	}
	if m.consumidorSolicitud != nil {
		ws = append(ws, m.consumidorSolicitud)
	}
	if m.consumidorRoles != nil {
		ws = append(ws, m.consumidorRoles)
	}
	if m.consumidorAlcance != nil {
		ws = append(ws, m.consumidorAlcance)
	}
	if m.consumidorRevocacion != nil {
		ws = append(ws, m.consumidorRevocacion)
	}
	return ws
}

// Revocacion devuelve el RevocationChecker que la raíz pasa a auth.Middleware
// (ADR 26 §3), o nil si no hay Deps.Broadcaster. Una raíz de producción debe
// tratar el nil como error de arranque: sin él, un token revocado sigue válido.
func (m *Module) Revocacion() auth.RevocationChecker {
	if m.revocacion == nil {
		return nil
	}
	return m.revocacion
}

// NOTA — SIN Consultas(): 00 dice que Consultas() existe solo si el módulo es
// destino de una arista síncrona ENTRANTE EN PROCESO. La única arista entrante
// de mensajeria es bff → mensajeria, y es SIEMPRE HTTP (05, 09): su adaptador
// vive en pf-svc-bff, no hay consumidor en proceso. Por eso mensajeria no expone
// Consultas(). (Interpretación registrada para que 00 la precise; ver README.)
// Superado en el despliegue compuesto: core resuelve bff→mensajeria en proceso
// por Emergencias() y Conversaciones(), no por un Consultas() genérico.

// handlersConversacion y handlersBandeja son el ÚNICO cableado de dependencias
// de la conversación y la bandeja. Los usan Routes (HTTP) y Conversaciones() (en
// proceso), de modo que ambas superficies llamen a las mismas instancias de los
// casos de uso.
func (m *Module) handlersConversacion() convhttp.Handlers {
	return convhttp.Handlers{
		Autz:         m.autz,
		Reclamos:     m.reclamos,
		Reclamo:      m.reclamos,
		Conversacion: m.conversacion,
		Catalogos:    m.deps.Catalogos,
		Atencion:     m.conversacion,
		Auditoria:    m.auditoria,
	}
}

func (m *Module) handlersBandeja() bandejashttp.Handlers {
	return bandejashttp.Handlers{
		Autz:    m.autz,
		Bandeja: m.bandejas,
	}
}
