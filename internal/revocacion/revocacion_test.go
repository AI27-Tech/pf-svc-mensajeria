package revocacion

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AI27-Tech/pf-pkg-platform-go/bus"
	"github.com/AI27-Tech/pf-pkg-platform-go/bus/memory"
	"github.com/AI27-Tech/pf-pkg-platform-go/worker"
)

type consultaFalsa struct {
	mu        sync.Mutex
	ids       []string
	errLista  error
	revocada  bool
	errSesion error
	consultas int
}

func (c *consultaFalsa) ListarRevocadas(context.Context) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ids, c.errLista
}
func (c *consultaFalsa) ObtenerSesion(context.Context, string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.consultas++
	return c.revocada, c.errSesion
}

func (c *consultaFalsa) nConsultas() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.consultas
}

// reloj es un reloj manual seguro entre goroutines (el handler lo lee).
type reloj struct{ ns atomic.Int64 }

func nuevoReloj(t time.Time) *reloj     { r := &reloj{}; r.ns.Store(t.UnixNano()); return r }
func (r *reloj) ahora() time.Time       { return time.Unix(0, r.ns.Load()) }
func (r *reloj) avanza(d time.Duration) { r.ns.Add(int64(d)) }

// esperarHasta sondea cond hasta 2 s; sin sleeps fijos.
func esperarHasta(t *testing.T, msg string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("no se cumplió a tiempo: %s", msg)
}

func TestRevocadaLocalGanaSinConsultar(t *testing.T) {
	c := &consultaFalsa{}
	p := NuevaProyeccion(time.Now, c)
	p.Senal()
	p.Marcar("s1")
	if !p.Revocada(context.Background(), "s1") || p.Revocada(context.Background(), "s2") || c.consultas != 0 {
		t.Fatalf("consultas=%d", c.consultas)
	}
}

func TestFrescuraYFallback(t *testing.T) {
	rl := nuevoReloj(time.Unix(1000, 0))
	c := &consultaFalsa{}
	p := NuevaProyeccion(rl.ahora, c)
	p.Senal()
	ctx := context.Background()

	rl.avanza(UmbralFrescura) // justo en el umbral: sigue fresco
	if p.Revocada(ctx, "s") || c.consultas != 0 {
		t.Fatal("en el umbral no debe consultar")
	}
	rl.avanza(time.Second) // obsoleto: cae a identidad
	if p.Revocada(ctx, "s") || c.consultas != 1 {
		t.Fatalf("identidad confirma vigencia: debe permitir (consultas=%d)", c.consultas)
	}
	c.revocada = true
	if !p.Revocada(ctx, "s") {
		t.Fatal("identidad confirma revocación: debe rechazar")
	}
	c.revocada, c.errSesion = false, errors.New("caída")
	if !p.Revocada(ctx, "s") {
		t.Fatal("identidad no responde: debe fallar cerrado")
	}
	p.Senal() // vuelve la señal del canal: ruta local otra vez
	n := c.consultas
	if p.Revocada(ctx, "s") || c.consultas != n {
		t.Fatal("con canal fresco no debe consultar")
	}
}

// Hallazgo 3 de la revisión: una réplica recién creada no cuenta como fresca. Sin
// señal del canal consulta a identidad (fail-closed si no responde), no da por
// buena una proyección que aún no converge.
func TestReplicaNuevaNoEsFrescaAntesDeLaPrimeraSenal(t *testing.T) {
	c := &consultaFalsa{revocada: true}
	p := NuevaProyeccion(time.Now, c)
	ctx := context.Background()
	if !p.Revocada(ctx, "s") || c.nConsultas() != 1 {
		t.Fatalf("sin señal debe consultar a identidad y rechazar lo revocado (consultas=%d)", c.nConsultas())
	}
	c.revocada, c.errSesion = false, errors.New("caída")
	if !p.Revocada(ctx, "s") {
		t.Fatal("sin señal e identidad caída: fail-closed")
	}
	p.Senal()
	n := c.nConsultas()
	if p.Revocada(ctx, "s") || c.nConsultas() != n {
		t.Fatal("con la primera señal pasa a fresca y no consulta")
	}
}

// Latido que llega vs. latido que no llega. La suscripción de memory existe desde
// NuevoConsumidor, así que lo enviado antes de Run se encola: no hace falta
// reenviar en bucle. Cada paso se prueba con un sobre que SOLO él puede haber
// causado (el reloj avanza antes, y la señal solo vale el reloj de ese instante).
func TestConsumidorLatidoQueLlegaYUnoQueNo(t *testing.T) {
	b := memory.Nuevo(bus.NuevoRegistry(nil), memory.Opciones{})
	rl := nuevoReloj(time.Unix(1000, 0))
	c := &consultaFalsa{}
	p := NuevaProyeccion(rl.ahora, c)
	w, err := NuevoConsumidor(b, p)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = w.Run(ctx) }()

	marcada := func(id string) bool {
		p.mu.RLock()
		defer p.mu.RUnlock()
		_, ok := p.revocadas[id]
		return ok
	}
	senalEn := func(ts time.Time) func() bool {
		return func() bool { return p.ultima.Load() == ts.UnixNano() }
	}

	// 1. sesion.revocada marca el tombstone y refresca la señal.
	t0 := rl.ahora()
	_ = b.Broadcast(ctx, bus.Sobre{Tipo: TipoSesionRevocada, AgregadoID: "s1"})
	esperarHasta(t, "sesion.revocada marca s1", func() bool { return marcada("s1") })
	if !senalEn(t0)() {
		t.Fatal("sesion.revocada debe refrescar la señal")
	}

	// 2. Sin latido: pasada la ventana el canal está obsoleto y consulta.
	rl.avanza(UmbralFrescura + time.Second)
	if p.Revocada(ctx, "otra") || c.nConsultas() != 1 {
		t.Fatalf("sin latido el canal es obsoleto y debe consultar (consultas=%d)", c.nConsultas())
	}
	if senalEn(rl.ahora())() {
		t.Fatal("no llegó nada: la señal no debe haberse movido")
	}

	// 3. Un latido que llega refresca la señal (solo él pudo hacerlo) y no marca.
	t1 := rl.ahora()
	_ = b.Broadcast(ctx, bus.Sobre{Tipo: "bus.heartbeat", AgregadoID: "no-es-sesion"})
	esperarHasta(t, "el latido refresca la señal", senalEn(t1))
	if marcada("no-es-sesion") {
		t.Fatal("un latido no debe marcar tombstone")
	}
	n := c.nConsultas()
	if p.Revocada(ctx, "otra") || c.nConsultas() != n {
		t.Fatal("tras el latido el canal es fresco: no consulta")
	}
}

// suscripcionFalsa no hace nada; Ready se puede fallar a voluntad.
type suscripcionFalsa struct {
	arranco  chan struct{} // se cierra al llamar Run (nil: no se observa)
	once     sync.Once
	errRun   error // si no es nil, Run lo devuelve de inmediato
	errReady atomic.Pointer[error]
}

func (*suscripcionFalsa) Name() string { return "falsa" }
func (s *suscripcionFalsa) Ready(context.Context) error {
	if e := s.errReady.Load(); e != nil {
		return *e
	}
	return nil
}
func (s *suscripcionFalsa) Run(ctx context.Context) error {
	if s.arranco != nil {
		s.once.Do(func() { close(s.arranco) })
	}
	if s.errRun != nil {
		return s.errRun
	}
	<-ctx.Done()
	return nil
}

// correr lanza r.Run y devuelve cancelar y esperar (con su error).
func correr(r worker.Worker) (cancel func(), espera func() error) {
	ctx, cancel := context.WithCancel(context.Background())
	res := make(chan error, 1)
	go func() { res <- r.Run(ctx) }()
	return cancel, func() error {
		select {
		case e := <-res:
			return e
		case <-time.After(2 * time.Second):
			return errors.New("Run no terminó en 2 s")
		}
	}
}

func TestReconstructorNotReadyHastaConverger(t *testing.T) {
	c := &consultaFalsa{ids: []string{"a", "b"}}
	p := NuevaProyeccion(time.Now, c)
	r := NuevoReconstructor(&suscripcionFalsa{}, c, p)
	if r.Ready(context.Background()) == nil {
		t.Fatal("antes de correr debe estar not-ready")
	}
	cancel, espera := correr(r)
	ctx := context.Background()
	esperarHasta(t, "converge", func() bool { return r.Ready(ctx) == nil })
	if !p.Revocada(ctx, "a") || !p.Revocada(ctx, "b") {
		t.Fatal("tras converger debe tener el snapshot cargado")
	}
	cancel()
	if err := espera(); err != nil {
		t.Fatal(err)
	}
}

// Tras converger, el reconstructor delega Ready en la suscripción: lo que ella
// reporte, él lo expone. Qué reporta la suscripción real de Redis es de
// plataforma (v0.1.18): espera la primera suscripción y después un corte de
// Redis no la pone en 503; esa degradación la cubre el fallback por frescura de
// 15 s (ADR 26 §5). Aquí solo se prueba la delegación, con una suscripción falsa.
func TestReadyDelegaEnLaSuscripcionTrasConverger(t *testing.T) {
	c := &consultaFalsa{}
	s := &suscripcionFalsa{}
	r := NuevoReconstructor(s, c, NuevaProyeccion(time.Now, c))
	cancel, espera := correr(r)
	ctx := context.Background()
	esperarHasta(t, "converge", func() bool { return r.Ready(ctx) == nil })
	e := errors.New("suscripción no lista")
	s.errReady.Store(&e)
	if err := r.Ready(ctx); err == nil || !strings.Contains(err.Error(), "suscripción no lista") {
		t.Fatalf("Ready debe delegar en la suscripción: %v", err)
	}
	cancel()
	_ = espera()
}

// snapshotQueEsperaLaSuscripcion solo responde si la suscripción ya arrancó: si
// Run lanzara la suscripción DESPUÉS del snapshot, esperaría hasta el tope y el
// test fallaría. Es lo que se puede observar del orden sin sleeps: se lanza antes
// y sin esperar al snapshot (no prueba que esté activa; ver nota del paquete).
type snapshotQueEsperaLaSuscripcion struct {
	susp   *suscripcionFalsa
	visto  atomic.Bool
	timout atomic.Bool
}

func (s *snapshotQueEsperaLaSuscripcion) ListarRevocadas(context.Context) ([]string, error) {
	select {
	case <-s.susp.arranco:
		s.visto.Store(true)
	case <-time.After(2 * time.Second):
		s.timout.Store(true)
	}
	return nil, nil
}
func (*snapshotQueEsperaLaSuscripcion) ObtenerSesion(context.Context, string) (bool, error) {
	return false, nil
}

func TestLaSuscripcionSeLanzaSinEsperarAlSnapshot(t *testing.T) {
	susp := &suscripcionFalsa{arranco: make(chan struct{})}
	snap := &snapshotQueEsperaLaSuscripcion{susp: susp}
	r := NuevoReconstructor(susp, snap, NuevaProyeccion(time.Now, snap))
	cancel, espera := correr(r)
	esperarHasta(t, "converge", func() bool { return r.Ready(context.Background()) == nil })
	cancel()
	_ = espera()
	if snap.timout.Load() || !snap.visto.Load() {
		t.Fatal("el snapshot corrió sin que la suscripción se hubiera lanzado")
	}
}

// snapshotQueFalla falla n veces y luego entrega ids.
type snapshotQueFalla struct {
	mu      sync.Mutex
	fallos  int
	llamado int
	err     error
}

func (s *snapshotQueFalla) ListarRevocadas(context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.llamado++
	if s.llamado <= s.fallos {
		return nil, s.err
	}
	return []string{"x"}, nil
}
func (s *snapshotQueFalla) ObtenerSesion(context.Context, string) (bool, error) { return false, nil }
func (s *snapshotQueFalla) llamadas() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.llamado
}

// bufLog es un buffer seguro para el handler de slog.
type bufLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *bufLog) Write(p []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.b.Write(p) }
func (l *bufLog) String() string              { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func disparada() <-chan time.Time { c := make(chan time.Time, 1); c <- time.Time{}; return c }

func TestReintentoConBackoffExponencialConTopeYLog(t *testing.T) {
	snap := &snapshotQueFalla{fallos: 7, err: errors.New("estado 401")}
	p := NuevaProyeccion(time.Now, snap)
	r := NuevoReconstructor(&suscripcionFalsa{}, snap, p).(*reconstructor)
	var bases []time.Duration
	r.pausa = func(base time.Duration) <-chan time.Time { bases = append(bases, base); return disparada() }
	logs := &bufLog{}
	r.log = slog.New(slog.NewTextHandler(logs, nil))

	cancel, espera := correr(r)
	esperarHasta(t, "converge tras 7 fallos", func() bool { return r.Ready(context.Background()) == nil })
	cancel()
	_ = espera()

	s := time.Second
	if want := []time.Duration{2 * s, 4 * s, 8 * s, 16 * s, 30 * s, 30 * s, 30 * s}; !reflect.DeepEqual(bases, want) {
		t.Fatalf("backoff = %v, quería %v", bases, want)
	}
	out := logs.String()
	if n := strings.Count(out, "level=WARN"); n != 7 {
		t.Fatalf("un warn por fallo: %d\n%s", n, out)
	}
	if !strings.Contains(out, "estado 401") || strings.Contains(out, "http") {
		t.Fatalf("el log lleva la causa y nunca una URL:\n%s", out)
	}
	if !strings.Contains(out, "convergió") {
		t.Fatalf("debe registrar la convergencia:\n%s", out)
	}
}

func TestJitterQuedaEntreLaMitadYLaBase(t *testing.T) {
	base := 40 * time.Millisecond
	t0 := time.Now()
	<-conJitter(base)
	if d := time.Since(t0); d < base/2-time.Millisecond || d > base+30*time.Millisecond {
		t.Fatalf("jitter fuera de [base/2, base]: %v", d)
	}
}

func TestCancelarDuranteElReintentoTermina(t *testing.T) {
	snap := &snapshotQueFalla{fallos: 1 << 30, err: errors.New("identidad caída")}
	r := NuevoReconstructor(&suscripcionFalsa{}, snap, NuevaProyeccion(time.Now, snap)).(*reconstructor)
	r.espera = time.Hour // la espera real no termina sola: solo el contexto
	cancel, espera := correr(r)
	esperarHasta(t, "primer fallo registrado", func() bool {
		err := r.Ready(context.Background())
		return err != nil && strings.Contains(err.Error(), "no convergió")
	})
	cancel()
	if err := espera(); err != nil {
		t.Fatalf("cancelar no es error: %v", err)
	}
	if r.convergido.Load() || snap.llamadas() != 1 {
		t.Fatal("no debió converger ni reintentar tras cancelar")
	}
}

// Hallazgo 2/4: una suscripción muerta durante el reintento no se oculta.
func TestErrorDeLaSuscripcionDuranteElReintentoSePropaga(t *testing.T) {
	snap := &snapshotQueFalla{fallos: 1 << 30, err: errors.New("identidad caída")}
	r := NuevoReconstructor(&suscripcionFalsa{errRun: errors.New("canal caído")}, snap, NuevaProyeccion(time.Now, snap)).(*reconstructor)
	r.pausa = func(time.Duration) <-chan time.Time { return nil } // nunca dispara
	_, espera := correr(r)
	if err := espera(); err == nil || !strings.Contains(err.Error(), "canal caído") {
		t.Fatalf("Run debe devolver el error de la suscripción: %v", err)
	}
}

func TestReconstructorReintentaElSnapshotYConverge(t *testing.T) {
	snap := &snapshotQueFalla{fallos: 2, err: errors.New("identidad caída")}
	p := NuevaProyeccion(time.Now, snap)
	r := NuevoReconstructor(&suscripcionFalsa{}, snap, p).(*reconstructor)
	r.pausa = func(time.Duration) <-chan time.Time { return disparada() }
	cancel, espera := correr(r)
	ctx := context.Background()
	esperarHasta(t, "converge", func() bool { return r.Ready(ctx) == nil })
	if !p.Revocada(ctx, "x") {
		t.Fatal("al volver identidad debe converger con el snapshot")
	}
	cancel()
	_ = espera()
}
