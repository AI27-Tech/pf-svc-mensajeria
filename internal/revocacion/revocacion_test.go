package revocacion

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AI27-Tech/pf-pkg-platform-go/bus"
	"github.com/AI27-Tech/pf-pkg-platform-go/bus/memory"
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
	c.consultas++
	return c.revocada, c.errSesion
}

type reloj struct{ t time.Time }

func (r *reloj) ahora() time.Time { return r.t }

func TestRevocadaLocalGanaSinConsultar(t *testing.T) {
	c := &consultaFalsa{}
	p := NuevaProyeccion(time.Now, c)
	p.Marcar("s1")
	if !p.Revocada(context.Background(), "s1") || p.Revocada(context.Background(), "s2") || c.consultas != 0 {
		t.Fatalf("consultas=%d", c.consultas)
	}
}

func TestFrescuraYFallback(t *testing.T) {
	rl := &reloj{t: time.Unix(1000, 0)}
	c := &consultaFalsa{}
	p := NuevaProyeccion(rl.ahora, c)
	ctx := context.Background()

	rl.t = rl.t.Add(UmbralFrescura) // justo en el umbral: sigue fresco
	if p.Revocada(ctx, "s") || c.consultas != 0 {
		t.Fatal("en el umbral no debe consultar")
	}
	rl.t = rl.t.Add(time.Second) // obsoleto: cae a identidad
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

func TestConsumidorMarcaSoloRevocadasYRefrescaConTodo(t *testing.T) {
	b := memory.Nuevo(bus.NuevoRegistry(nil), memory.Opciones{})
	rl := &reloj{t: time.Unix(1000, 0)}
	p := NuevaProyeccion(rl.ahora, nil)
	w, err := NuevoConsumidor(b, p)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = w.Run(ctx) }()

	rl.t = rl.t.Add(time.Hour)
	enviar := func(tipo, id string) {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			_ = b.Broadcast(ctx, bus.Sobre{Tipo: tipo, AgregadoID: id})
			if p.Revocada(ctx, id) || tipo != TipoSesionRevocada {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	enviar(TipoSesionRevocada, "s1")
	enviar("bus.heartbeat", "no-es-sesion")
	if !p.Revocada(ctx, "s1") {
		t.Fatal("sesion.revocada debe marcar el tombstone")
	}
	if p.Revocada(ctx, "no-es-sesion") {
		t.Fatal("un latido no debe marcar tombstone")
	}
	if got := time.Unix(0, p.ultima.Load()); got.Before(rl.t) {
		t.Fatalf("el sobre debe refrescar la señal: %v", got)
	}
}

type suscripcionFalsa struct{ listo chan struct{} }

func (suscripcionFalsa) Name() string                { return "falsa" }
func (suscripcionFalsa) Ready(context.Context) error { return nil }
func (s suscripcionFalsa) Run(ctx context.Context) error {
	<-ctx.Done()
	return nil
}

func TestReconstructorNotReadyHastaConverger(t *testing.T) {
	c := &consultaFalsa{ids: []string{"a", "b"}}
	p := NuevaProyeccion(time.Now, c)
	r := NuevoReconstructor(suscripcionFalsa{}, c, p)
	if r.Ready(context.Background()) == nil {
		t.Fatal("antes de correr debe estar not-ready")
	}
	ctx, cancel := context.WithCancel(context.Background())
	hecho := make(chan struct{})
	go func() { _ = r.Run(ctx); close(hecho) }()
	deadline := time.Now().Add(2 * time.Second)
	for r.Ready(ctx) != nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if r.Ready(ctx) != nil || !p.Revocada(ctx, "a") || !p.Revocada(ctx, "b") {
		t.Fatal("tras converger debe estar ready con el snapshot cargado")
	}
	cancel()
	<-hecho
}

func TestReconstructorReintentaElSnapshotYConverge(t *testing.T) {
	c := &consultaFalsa{errLista: errors.New("identidad caída")}
	p := NuevaProyeccion(time.Now, c)
	r := NuevoReconstructor(suscripcionFalsa{}, c, p).(*reconstructor)
	r.espera = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	hecho := make(chan struct{})
	go func() { _ = r.Run(ctx); close(hecho) }()

	var err error
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if err = r.Ready(ctx); err != nil && strings.Contains(err.Error(), "no convergió") {
			break
		}
	}
	if err == nil || !strings.Contains(err.Error(), "identidad caída") {
		t.Fatalf("not-ready debe traer la causa: %v", err)
	}
	c.mu.Lock()
	c.errLista, c.ids = nil, []string{"x"}
	c.mu.Unlock()
	for deadline := time.Now().Add(2 * time.Second); r.Ready(ctx) != nil && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
	}
	if r.Ready(ctx) != nil || !p.Revocada(ctx, "x") {
		t.Fatal("al volver identidad debe converger solo")
	}
	cancel()
	<-hecho
}
