package mensajeria

import (
	"context"
	"strings"
	"testing"

	"github.com/AI27-Tech/pf-pkg-platform-go/bus"
	"github.com/AI27-Tech/pf-pkg-platform-go/bus/memory"
)

type revocacionFalsa struct{}

func (revocacionFalsa) ListarRevocadas(context.Context) ([]string, error) { return nil, nil }
func (revocacionFalsa) ObtenerSesion(context.Context, string) (bool, error) {
	return false, nil
}

// Hallazgo 7 de la revisión: Broadcaster sin Revocacion fallaba abierto con el
// canal obsoleto; ahora New lo rechaza.
func TestNewRechazaBroadcasterSinRevocacion(t *testing.T) {
	b := memory.Nuevo(bus.NuevoRegistry(nil), memory.Opciones{})
	m, err := New(Pools{}, Deps{Broadcaster: b})
	if err == nil || !strings.Contains(err.Error(), "Revocacion") || m != nil {
		t.Fatalf("m=%v err=%v: debe rechazar Broadcaster sin Revocacion", m, err)
	}
}

func TestNewSinBroadcasterNoHayRevocacion(t *testing.T) {
	m, err := New(Pools{}, Deps{Revocacion: revocacionFalsa{}})
	if err != nil {
		t.Fatal(err)
	}
	if m.Revocacion() != nil {
		t.Fatal("sin Broadcaster Revocacion() debe ser nil (la raíz lo trata como error)")
	}
	for _, w := range m.Workers() {
		if w.Name() == "mensajeria-revocacion" {
			t.Fatal("sin Broadcaster no hay worker de revocación")
		}
	}
}

func TestNewConBroadcasterYRevocacionCableaProyeccionYWorker(t *testing.T) {
	b := memory.Nuevo(bus.NuevoRegistry(nil), memory.Opciones{})
	m, err := New(Pools{}, Deps{Broadcaster: b, Revocacion: revocacionFalsa{}})
	if err != nil {
		t.Fatal(err)
	}
	if m.Revocacion() == nil {
		t.Fatal("Revocacion() debe devolver el RevocationChecker")
	}
	var n int
	for _, w := range m.Workers() {
		if w.Name() == "mensajeria-revocacion" {
			n++
			// Envuelto por el reconstructor: not-ready hasta converger.
			if w.Ready(context.Background()) == nil {
				t.Fatal("antes de converger el worker debe estar not-ready")
			}
		}
	}
	if n != 1 {
		t.Fatalf("Workers() debe traer mensajeria-revocacion una vez, trae %d", n)
	}
}
