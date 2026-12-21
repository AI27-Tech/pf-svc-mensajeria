package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/AI27-Tech/pf-pkg-contracts/packages/api-client-go/registro"
	"github.com/AI27-Tech/pf-pkg-platform-go/auth"
)

func TestRegistroDelContrato(t *testing.T) {
	reg := registroDelContrato()
	if len(registro.Tipos) == 0 {
		t.Fatal("el registro del contrato está vacío")
	}
	for _, tp := range registro.Tipos {
		if !reg.Allowed(tp.Tipo, int(tp.Version)) {
			t.Errorf("%s@%d del contrato debe aceptarse", tp.Tipo, tp.Version)
		}
	}
	if !reg.Allowed("viaje.cerrado", 1) {
		t.Error("viaje.cerrado@1 debe aceptarse")
	}
	if reg.Allowed("viaje.inventado", 1) {
		t.Error("un tipo inventado debe rechazarse")
	}
}

func TestVariablesDelBus(t *testing.T) {
	env := func(d string) func(string) string {
		return func(string) string { return d }
	}
	if v := variablesDelBus(env("")); len(v) != 1 || v[0] != "NATS_URL" {
		t.Errorf("sin driver exige NATS_URL, obtuvo %v", v)
	}
	if v := variablesDelBus(env("aws")); v != nil {
		t.Errorf("con aws no exige variables propias, obtuvo %v", v)
	}
}

type doerFalso struct {
	visto *http.Request
	err   error
}

func (d *doerFalso) Do(r *http.Request) (*http.Response, error) {
	d.visto = r
	return &http.Response{StatusCode: 200, Body: http.NoBody}, d.err
}

func TestDoerConToken(t *testing.T) {
	const token = "tok-secreto-123"
	falso := &doerFalso{}
	d := doerConToken{token: token, next: falso}
	orig, _ := http.NewRequest(http.MethodGet, "http://identidad.invalid/x", nil)
	if _, err := d.Do(orig); err != nil {
		t.Fatal(err)
	}
	if got := falso.visto.Header.Get("Authorization"); got != "Bearer "+token {
		t.Errorf("Authorization = %q", got)
	}
	if orig.Header.Get("Authorization") != "" {
		t.Error("no debe mutar la petición original")
	}
}

func TestDoerConTokenNoFiltraEnErrores(t *testing.T) {
	const token = "tok-secreto-123"
	// Cliente real contra un puerto cerrado: el error de red no debe traer el token.
	d := nuevoDoerConToken("  "+token+"\n", nil)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://127.0.0.1:1/x", nil)
	_, err := d.Do(req)
	if err == nil {
		t.Fatal("se esperaba error de conexión")
	}
	if strings.Contains(err.Error(), token) {
		t.Errorf("el error filtra el token: %v", err)
	}
	// Token con salto de línea interno: el error de cabecera tampoco debe repetirlo.
	d = nuevoDoerConToken("ab\ncd"+token, nil)
	_, err = d.Do(req)
	if err == nil || strings.Contains(err.Error(), token) {
		t.Errorf("error inesperado o con token: %v", err)
	}
}

type autenticadorFalso struct{}

func (autenticadorFalso) VerifyToken(_ context.Context, tok string) (*auth.Claims, error) {
	if tok != "bueno" {
		return nil, errors.New("inválido")
	}
	return &auth.Claims{Subject: "s1"}, nil
}

func TestMontarProtegidas(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
	montarProtegidas(mux, func(m *http.ServeMux) {
		m.HandleFunc("GET /api/v1/x", func(w http.ResponseWriter, r *http.Request) {
			if auth.ClaimsFromContext(r.Context()) == nil {
				w.WriteHeader(500)
				return
			}
			w.WriteHeader(204)
		})
	}, autenticadorFalso{})

	casos := []struct {
		ruta, authz string
		want        int
	}{
		{"/health", "", 200},
		{"/api/v1/x", "", 401},
		{"/api/v1/x", "Bearer malo", 401},
		{"/api/v1/x", "Bearer bueno", 204},
		{"/api/v1/inexistente", "", 401}, // sin token ni se revela qué rutas existen
	}
	for _, c := range casos {
		req := httptest.NewRequest(http.MethodGet, c.ruta, nil)
		if c.authz != "" {
			req.Header.Set("Authorization", c.authz)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s [%s] = %d, quería %d", c.ruta, c.authz, rec.Code, c.want)
		}
	}
}
