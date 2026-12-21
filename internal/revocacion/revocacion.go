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
// La ventana entre el snapshot y el canal se mitiga, no se cierra: la suscripción
// se LANZA antes de la precarga, pero nada confirma que ya esté activa. Tampoco
// se resincroniza tras un corte del canal ni se purgan los tombstones al pasar su
// expira_en; la expiración del JWT los vuelve inocuos. Ver README, «Límites».
package revocacion

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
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
	ultima   atomic.Int64 // UnixNano de la última señal del canal; 0 = ninguna todavía
	consulta Consulta
}

var _ auth.RevocationChecker = (*Proyeccion)(nil)

// NuevaProyeccion crea la proyección. Sin señal del canal no hay frescura: una
// réplica recién nacida se considera OBSOLETA (cae al fallback a identidad)
// hasta que llegue la primera señal (latido o evento, ≤ 5 s con el canal sano),
// en vez de dar por buena una proyección que aún no converge. reloj es time.Now
// en producción; consulta es el fallback a identidad (nil: solo tombstones
// locales, sin fallback).
func NuevaProyeccion(reloj func() time.Time, consulta Consulta) *Proyeccion {
	if reloj == nil {
		reloj = time.Now
	}
	return &Proyeccion{revocadas: make(map[string]struct{}), reloj: reloj, consulta: consulta}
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
	espera      time.Duration // primera espera entre reintentos de la precarga
	tope        time.Duration // la espera crece al doble hasta este tope
	log         *slog.Logger
	// pausa devuelve el canal que se cierra tras ~base (con jitter). Inyectable
	// para probar el backoff sin dormir.
	pausa func(base time.Duration) <-chan time.Time
}

// Backoff de la precarga: 2 s, 4 s, 8 s, 16 s y 30 s fijo, con jitter.
const (
	esperaInicial = 2 * time.Second
	esperaTope    = 30 * time.Second
)

// conJitter devuelve un tiempo entre base/2 y base: varias réplicas que arrancan
// juntas (un despliegue) no golpean a identidad a la vez.
func conJitter(base time.Duration) <-chan time.Time {
	return time.After(base/2 + rand.N(base/2+1))
}

// NuevoReconstructor envuelve el consumidor con la precarga del snapshot. La
// raíz lo arranca en lugar del consumidor desnudo.
func NuevoReconstructor(suscripcion worker.Worker, snapshot Consulta, proy *Proyeccion) worker.Worker {
	return &reconstructor{suscripcion: suscripcion, snapshot: snapshot, proy: proy,
		espera: esperaInicial, tope: esperaTope, log: slog.Default(), pausa: conJitter}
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

// Run lanza la suscripción ANTES de la precarga y luego converge. La suscripción
// se lanza, no se confirma: ver la nota de alcance del paquete. Si la precarga
// falla queda not-ready con la causa y la reintenta con backoff exponencial y
// jitter (2 s a 30 s), registrando cada fallo en warn; esa frecuencia ya está
// acotada por el backoff (a lo sumo uno cada ~15 s por réplica en régimen). Si la
// suscripción termina mientras se reintenta, Run devuelve su error: sin canal, la
// réplica no debe quedar «reintentando» a la vista de nadie.
func (r *reconstructor) Run(ctx context.Context) error {
	errSub := make(chan error, 1)
	go func() { errSub <- r.suscripcion.Run(ctx) }()

	// Reintenta hasta converger: identidad puede no estar arriba todavía (core y
	// mensajeria arrancan a la vez) y un solo fallo no debe dejar la réplica
	// not-ready hasta reiniciarla. Entre intentos, Ready reporta la causa.
	espera := r.espera
	for intento := 1; ; intento++ {
		ids, err := r.snapshot.ListarRevocadas(ctx)
		if err == nil {
			for _, id := range ids {
				r.proy.Marcar(id)
			}
			if intento > 1 {
				r.log.Info("precarga de revocación convergió", slog.Int("intentos", intento))
			}
			break
		}
		err = fmt.Errorf("precargar snapshot de revocadas: %w", err)
		r.errPrecarga.Store(&err)
		if ctx.Err() == nil {
			// El error viene del adaptador, sin URL ni cabeceras.
			r.log.Warn("precarga de revocación falló; se reintenta",
				slog.Int("intento", intento), slog.String("espera_base", espera.String()), slog.Any("error", err))
		}
		select {
		case <-ctx.Done():
			return <-errSub
		case e := <-errSub:
			if ctx.Err() != nil {
				return e
			}
			if e == nil {
				e = fmt.Errorf("terminó sin error")
			}
			return fmt.Errorf("suscripción de revocación caída antes de converger: %w", e)
		case <-r.pausa(espera):
		}
		espera = min(espera*2, r.tope)
	}
	r.convergido.Store(true)
	return <-errSub
}
