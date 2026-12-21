package revocacion

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// errorJSON es la forma Error de la plataforma que identidad devuelve en 4xx/5xx.
const errorJSON = `{"codigo":"x","mensaje":"y"}`

const (
	sesionA = "11111111-1111-4111-8111-111111111111"
	sesionB = "22222222-2222-4222-8222-222222222222"
)

func pagina(ids []string, sig string) string {
	items := make([]string, 0, len(ids))
	for _, id := range ids {
		items = append(items, fmt.Sprintf(`{"sesion_id":%q,"revocada_en":"2026-12-01T00:00:00Z","expira_en":"2026-12-02T00:00:00Z"}`, id))
	}
	cur := "null"
	if sig != "" {
		cur = fmt.Sprintf("%q", sig)
	}
	return fmt.Sprintf(`{"items":[%s],"cursor_siguiente":%s}`, strings.Join(items, ","), cur)
}

func nuevo(t *testing.T, h http.HandlerFunc) *RevocacionHTTP {
	t.Helper()
	// El cliente generado solo decodifica el cuerpo con Content-Type JSON.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	a, err := NewRevocacionHTTP(srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestListarRevocadasPagina(t *testing.T) {
	a := nuevo(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") == "" {
			fmt.Fprint(w, pagina([]string{sesionA}, "c2"))
			return
		}
		fmt.Fprint(w, pagina([]string{sesionB}, ""))
	})
	ids, err := a.ListarRevocadas(context.Background())
	if err != nil || len(ids) != 2 || ids[0] != sesionA || ids[1] != sesionB {
		t.Fatalf("ids=%v err=%v", ids, err)
	}
}

func TestListarRevocadasCursorRepetido(t *testing.T) {
	a := nuevo(t, func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, pagina(nil, "igual")) })
	if _, err := a.ListarRevocadas(context.Background()); err == nil {
		t.Fatal("un cursor repetido debe cortar el ciclo")
	}
}

func TestListarRevocadasEstadoNoOK(t *testing.T) {
	a := nuevo(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, errorJSON)
	})
	if _, err := a.ListarRevocadas(context.Background()); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("err=%v", err)
	}
}

func TestObtenerSesion(t *testing.T) {
	a := nuevo(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, sesionA):
			fmt.Fprintf(w, `{"sesion_id":%q,"revocada":true}`, sesionA)
		case strings.HasSuffix(r.URL.Path, sesionB):
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, errorJSON)
		default:
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, errorJSON)
		}
	})
	ctx := context.Background()
	if rev, err := a.ObtenerSesion(ctx, sesionA); err != nil || !rev {
		t.Errorf("revocada: %v %v", rev, err)
	}
	if rev, err := a.ObtenerSesion(ctx, sesionB); err != nil || rev {
		t.Errorf("404 debe ser no revocada sin error: %v %v", rev, err)
	}
	if _, err := a.ObtenerSesion(ctx, "33333333-3333-4333-8333-333333333333"); err == nil {
		t.Error("un 500 debe ser error")
	}
	if _, err := a.ObtenerSesion(ctx, "no-es-uuid"); err == nil {
		t.Error("un sesion_id inválido debe ser error")
	}
}

// Un error de red no debe traer la URL (host, ruta ni credenciales).
func TestErroresNoFiltranURL(t *testing.T) {
	a, err := NewRevocacionHTTP("http://usuario:clave-secreta@127.0.0.1:1", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, e1 := a.ListarRevocadas(context.Background())
	_, e2 := a.ObtenerSesion(context.Background(), sesionA)
	for _, e := range []error{e1, e2} {
		if e == nil {
			t.Fatal("se esperaba error")
		}
		for _, malo := range []string{"clave-secreta", "usuario", "127.0.0.1", "/api/v1"} {
			if strings.Contains(e.Error(), malo) {
				t.Errorf("el error filtra %q: %v", malo, e)
			}
		}
	}
}

func TestVencimientoSeConserva(t *testing.T) {
	a := nuevo(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := a.ObtenerSesion(ctx, sesionA); err == nil || !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("err=%v", err)
	}
}
