// Package revocacion es la proyección local de sesiones revocadas de mensajeria
// (ADR 26 §3, ADR 29 §3, DEC-057): el conjunto de sesion_id que cada réplica
// mantiene en memoria para que el middleware rechace un token cuya sesión ya se
// revocó. mensajeria tiene su PROPIA proyección, consumidor, snapshot y
// readiness: no comparte nada con otro módulo.
//
// Es el mismo patrón que internal/autorizacion de pf-svc-operacion y de bff,
// adaptado al puerto RevocacionPort de mensajeria. Dos copias más una tercera
// ya justifican extraerlo a pf-pkg-platform-go; hasta que se decida, se copia.
//
// La alimenta la difusión (bus.Broadcaster) a TODAS las réplicas, que reemite el
// reemisor de la raíz a partir del evento durable sesion.revocada. Corte máximo
// 30 s desde el commit en identidad hasta el rechazo HTTP (ADR 26 §6).
//
// Alcance (sin cursor): el catch-up por cursor de ADR 26 §4 no existe todavía.
// La ventana entre el snapshot y el canal se mitiga, no se cierra, arrancando la
// suscripción ANTES de la precarga. Tampoco se purgan los tombstones al pasar su
// expira_en; la expiración del JWT los vuelve inocuos.
package revocacion

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AI27-Tech/pf-pkg-platform-go/auth"
	"github.com/AI27-Tech/pf-pkg-platform-go/bus"
	"github.com/AI27-Tech/pf-pkg-platform-go/worker"
)

// NombreWorker es el nombre del worker en Workers() y en la readiness del proceso.
const NombreWorker = "mensajeria-revocacion"

// TipoSesionRevocada es el único tipo de sobre de la difusión que marca un
// tombstone. Los demás (el latido del canal) solo cuentan como señal de frescura.
const TipoSesionRevocada = "sesion.revocada"

// UmbralFrescura es la ventana sin señal tras la cual el canal se considera
// obsoleto y cada petición cae al fallback a identidad (ADR 26 §5).
const UmbralFrescura = 15 * time.Second

// Consulta es la parte del puerto RevocacionPort que usan el fallback y el
// snapshot, declarada aquí donde se usa.
type Consulta interface {
	ListarRevocadas(ctx context.Context) ([]string, error)
	ObtenerSesion(ctx context.Context, sesionID string) (revocada bool, err error)
}

// Proyeccion son los tombstones sesion_id → revocada, más la regla de frescura y
// fallback de ADR 26 §5. Implementa auth.RevocationChecker. Seguro para uso
// concurrente; Marcar es idempotente por sesion_id.
type Proyeccion struct {
	mu        sync.RWMutex
	revocadas map[string]struct{}

	reloj    func() time.Time
	ultima   atomic.Int64 // UnixNano de la última señal del canal
	consulta Consulta
}

var _ auth.RevocationChecker = (*Proyeccion)(nil)

// NuevaProyeccion crea la proyección. La señal del canal arranca en el instante
// de creación: una réplica recién nacida se considera fresca hasta que pase el
// umbral sin recibir nada. reloj es time.Now en producción; consulta es el
// fallback a identidad (nil: solo tombstones locales, sin fallback).
func NuevaProyeccion(reloj func() time.Time, consulta Consulta) *Proyeccion {
	if reloj == nil {
		reloj = time.Now
	}
	p := &Proyeccion{revocadas: make(map[string]struct{}), reloj: reloj, consulta: consulta}
	p.Senal()
	return p
}

// Senal registra que acaba de llegar una señal del canal (latido o evento real).
func (p *Proyeccion) Senal() { p.ultima.Store(p.reloj().UnixNano()) }

// Marcar registra una sesión como revocada.
func (p *Proyeccion) Marcar(sesionID string) {
	p.mu.Lock()
	p.revocadas[sesionID] = struct{}{}
	p.mu.Unlock()
}

// Revocada implementa auth.RevocationChecker (ADR 26 §3 y §5), en orden:
//
//  1. En el set local: se rechaza.
//  2. Canal fresco: se considera viva.
//  3. Canal obsoleto (>15 s sin señal): se consulta a identidad; si confirma
//     vigencia se permite; si confirma revocación o NO RESPONDE, se rechaza
//     (fail-closed).
func (p *Proyeccion) Revocada(ctx context.Context, sesionID string) bool {
	p.mu.RLock()
	_, enLocal := p.revocadas[sesionID]
	p.mu.RUnlock()
	if enLocal {
		return true
	}
	if p.consulta == nil || p.reloj().Sub(time.Unix(0, p.ultima.Load())) <= UmbralFrescura {
		return false
	}
	revocada, err := p.consulta.ObtenerSesion(ctx, sesionID)
	return err != nil || revocada
}

// NuevoConsumidor crea el worker que suscribe la difusión del canal. Cada sobre
// (revocación o latido) refresca la señal; solo sesion.revocada marca el
// tombstone. La frescura se mide por señal del canal, no por la llegada de
// revocaciones (ADR 26 §5).
func NuevoConsumidor(difusor bus.Broadcaster, p *Proyeccion) (worker.Worker, error) {
	return difusor.SubscribeBroadcast(func(_ context.Context, s bus.Sobre) error {
		p.Senal()
		if s.Tipo == TipoSesionRevocada {
			p.Marcar(s.AgregadoID)
		}
		return nil
	})
}

// reconstructor envuelve el consumidor con la precarga por snapshot (ADR 26 §4):
// not-ready hasta converger, y después delega en la readiness del consumidor.
type reconstructor struct {
	suscripcion worker.Worker
	snapshot    Consulta
	proy        *Proyeccion
	convergido  atomic.Bool
	errPrecarga atomic.Pointer[error]
	espera      time.Duration // entre reintentos de la precarga
}

// NuevoReconstructor envuelve el consumidor con la precarga del snapshot. La
// raíz lo arranca en lugar del consumidor desnudo.
func NuevoReconstructor(suscripcion worker.Worker, snapshot Consulta, proy *Proyeccion) worker.Worker {
	return &reconstructor{suscripcion: suscripcion, snapshot: snapshot, proy: proy, espera: 2 * time.Second}
}

func (r *reconstructor) Name() string { return NombreWorker }

func (r *reconstructor) Ready(ctx context.Context) error {
	if !r.convergido.Load() {
		if ep := r.errPrecarga.Load(); ep != nil {
			return fmt.Errorf("reconstrucción de revocación no convergió: %w", *ep)
		}
		return fmt.Errorf("reconstrucción de revocación en curso: not-ready")
	}
	return r.suscripcion.Ready(ctx)
}

// Run arranca la suscripción ANTES de la precarga y luego converge. Si la
// precarga falla queda not-ready con la causa y la reintenta cada 2 s (operacion
// y la proyección de alcance no reintentan; aquí sí, ver abajo). Si la
// suscripción falla al arrancar, su error se propaga: sin canal, la réplica no
// debe servir tráfico protegido.
func (r *reconstructor) Run(ctx context.Context) error {
	errSub := make(chan error, 1)
	go func() { errSub <- r.suscripcion.Run(ctx) }()

	// Reintenta hasta converger: identidad puede no estar arriba todavía (core y
	// mensajeria arrancan a la vez) y un solo fallo no debe dejar la réplica
	// not-ready hasta reiniciarla. Entre intentos, Ready reporta la causa.
	for {
		ids, err := r.snapshot.ListarRevocadas(ctx)
		if err == nil {
			for _, id := range ids {
				r.proy.Marcar(id)
			}
			break
		}
		err = fmt.Errorf("precargar snapshot de revocadas: %w", err)
		r.errPrecarga.Store(&err)
		select {
		case <-ctx.Done():
			return <-errSub
		case <-time.After(r.espera):
		}
	}
	r.convergido.Store(true)
	return <-errSub
}
