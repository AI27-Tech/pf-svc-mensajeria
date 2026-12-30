package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	idclient "github.com/AI27-Tech/pf-pkg-contracts/packages/api-client-go/identidad"
	"github.com/AI27-Tech/pf-pkg-contracts/packages/api-client-go/registro"
	"github.com/AI27-Tech/pf-pkg-platform-go/auth"
	"github.com/AI27-Tech/pf-pkg-platform-go/bus"
	busdriver "github.com/AI27-Tech/pf-pkg-platform-go/bus/driver"
	"github.com/AI27-Tech/pf-pkg-platform-go/bus/memory"
	"github.com/AI27-Tech/pf-pkg-platform-go/server"
	"github.com/AI27-Tech/pf-pkg-platform-go/worker"
	mensajeria "github.com/AI27-Tech/pf-svc-mensajeria"
	identidadhttp "github.com/AI27-Tech/pf-svc-mensajeria/adapters/http/identidad"
	"github.com/AI27-Tech/pf-svc-mensajeria/internal/conversacion"
	"github.com/golang-jwt/jwt/v5"
)

func TestRegistroDelContrato(t *testing.T) {
	reg := registroDelContrato()
	if len(registro.Tipos) == 0 {
		t.Fatal("el registro del contrato está vacío")
	}
	if !reg.Allowed("viaje.cerrado", 1) {
		t.Error("viaje.cerrado@1 debe aceptarse")
	}
	if reg.Allowed("viaje.inventado", 1) {
		t.Error("un tipo inventado debe rechazarse")
	}
	if reg.Allowed("viaje.cerrado", 99) {
		t.Error("una versión equivocada de un tipo conocido debe rechazarse")
	}
}

// suscriptorQueRegistra guarda los filtros de tipos con que el módulo se suscribe.
type suscriptorQueRegistra struct{ tipos []string }

func (s *suscriptorQueRegistra) Subscribe(_ string, _ bus.Sensibilidad, filtro []string, _ bus.Handler) (worker.Worker, error) {
	s.tipos = append(s.tipos, filtro...)
	return nil, nil
}

// sinContratoConocido son tipos que mensajeria publica y que el registro del
// contrato (pin tracer.46) aún no trae: con el bus real el productor los descarta
// con log. Cierra con una ola de pf-pkg-contracts; al registrarse, la prueba
// obliga a quitarlos de aquí.
var sinContratoConocido = map[string]bool{"emergencia.liberada": true}

// tipoPublicado extrae los `Tipo: "x"` de outbox.Event en el código del módulo.
var tipoPublicado = regexp.MustCompile(`Tipo:\s+"([a-z_.]+)",`)

// Con el bus real (D6) el productor descarta con log lo que el registro rechaza,
// y un consumidor no puede suscribirse a un tipo no registrado: la prueba exige
// que todo lo que mensajeria publica y consume esté en el registro del contrato.
func TestRegistroCubreLoQueMensajeriaPublicaYConsume(t *testing.T) {
	reg := registroDelContrato()

	// Consumidos: los filtros reales de Subscribe, capturados al construir el módulo.
	sub := &suscriptorQueRegistra{}
	if _, err := mensajeria.New(mensajeria.Pools{}, mensajeria.Deps{
		Subscriber: sub,
		Catalogos:  struct{ mensajeria.CatalogosLector }{},
	}); err != nil {
		t.Fatal(err)
	}
	if len(sub.tipos) == 0 {
		t.Fatal("no se capturó ningún tipo consumido")
	}
	// Publicados: literales de outbox.Event en internal/ más el recibo dinámico
	// ("recibo." + tipo), de las constantes del módulo. Versión: el publicador usa 1 por omisión.
	publicados := []string{"recibo." + string(conversacion.ReciboEntregado), "recibo." + string(conversacion.ReciboLeido)}
	err := filepath.WalkDir("../../internal", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return err
		}
		src, err := os.ReadFile(p)
		for _, m := range tipoPublicado.FindAllStringSubmatch(string(src), -1) {
			publicados = append(publicados, m[1])
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(publicados) < 10 {
		t.Fatalf("se esperaban al menos 10 tipos publicados, se hallaron %v", publicados)
	}
	for _, tp := range sub.tipos {
		if !reg.Allowed(tp, 1) {
			t.Errorf("consume %q@1 y el registro del contrato no lo trae", tp)
		}
	}
	for _, tp := range publicados {
		switch ok := reg.Allowed(tp, 1); {
		case !ok && !sinContratoConocido[tp]:
			t.Errorf("publica %q@1 y el registro del contrato no lo trae", tp)
		case ok && sinContratoConocido[tp]:
			t.Errorf("%q ya está en el registro: quitarlo de sinContratoConocido", tp)
		}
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

// El doer real contra un servidor real: el token llega en la cabecera.
func TestDoerConTokenEnviaCabeceraReal(t *testing.T) {
	const token = "tok-secreto-123"
	var visto string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		visto = r.Header.Get("Authorization")
	}))
	defer srv.Close()
	d := nuevoDoerConToken("  "+token+"\n", nil)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	resp, err := d.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if visto != "Bearer "+token {
		t.Errorf("Authorization = %q", visto)
	}
}

// Lo que sí podría filtrar: el error final de ListarAlcances (envuelto por el
// adaptador) cuando identidad responde 500 o no responde. No debe traer el token
// ni la URL de identidad.
func TestListarAlcancesNoFiltraTokenNiURL(t *testing.T) {
	const token = "tok-secreto-123"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom "+r.Header.Get("Authorization"), http.StatusInternalServerError)
	}))
	cerrado := httptest.NewServer(http.NotFoundHandler())
	urlCerrado := cerrado.URL
	cerrado.Close() // conexión rechazada

	// En 500 el error no trae la URL; sin conexión, net/http sí nombra la URL (sin
	// la contraseña): se exige que ni token ni contraseña de la URL salgan.
	conCreds := strings.Replace(urlCerrado, "http://", "http://usuario:clave-secreta@", 1)
	casos := []struct {
		nombre, base string
		sinURL       bool
	}{{"500", srv.URL, true}, {"sin conexión", urlCerrado, false}, {"URL con credenciales", conCreds, false}}
	for _, c := range casos {
		t.Run(c.nombre, func(t *testing.T) {
			a, err := identidadhttp.NewAlcancesHTTP(c.base, nuevoDoerConToken(token, nil))
			if err != nil {
				t.Fatal(err)
			}
			_, err = a.ListarAlcances(context.Background(), idclient.ListarAlcancesParams{})
			if err == nil {
				t.Fatal("se esperaba error")
			}
			msg := err.Error()
			if strings.Contains(msg, token) || strings.Contains(msg, "clave-secreta") {
				t.Errorf("el error filtra credenciales: %v", err)
			}
			if c.sinURL && strings.Contains(msg, strings.TrimPrefix(c.base, "http://")) {
				t.Errorf("el error trae la URL de identidad: %v", err)
			}
		})
	}
	srv.Close()
}

type autenticadorFalso struct{}

func (autenticadorFalso) VerifyToken(_ context.Context, tok string) (*auth.Claims, error) {
	switch tok {
	case "bueno":
		return &auth.Claims{Subject: "s1", SesionID: "viva"}, nil
	case "revocado":
		return &auth.Claims{Subject: "s1", SesionID: "muerta"}, nil
	}
	return nil, errors.New("inválido")
}

type revocadorFalso struct{}

func (revocadorFalso) Revocada(_ context.Context, id string) bool { return id == "muerta" }

func TestMontarProtegidas(t *testing.T) {
	// Servidor real: /health y /ready los registra server.New en el mux raíz.
	mux := server.New(":0").Mux()
	montarProtegidas(mux, func(m *http.ServeMux) {
		m.HandleFunc("GET /api/v1/x", func(w http.ResponseWriter, r *http.Request) {
			if auth.ClaimsFromContext(r.Context()) == nil {
				w.WriteHeader(500)
				return
			}
			w.WriteHeader(204)
		})
	}, autenticadorFalso{}, revocadorFalso{})

	casos := []struct {
		ruta, authz string
		want        int
	}{
		{"/health", "", 200},
		{"/ready", "", 503}, // sin MarkReady: no listo, pero no 401 (fuera del middleware)
		{"/api/v1/x", "", 401},
		{"/api/v1/x", "Bearer malo", 401},
		{"/api/v1/x", "Bearer bueno", 204},
		{"/api/v1/x", "Bearer revocado", 401}, // firma válida, sesión revocada
		{"/api/v1/inexistente", "", 401},      // sin token ni se revela qué rutas existen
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

func TestRunExigeTokenDeServicioNoVacioYEmisor(t *testing.T) {
	env := map[string]string{
		envDBChat: "x", envDBDespacho: "x", envCatalogosBase: "http://c.invalid",
		envIdentidadBase: "http://i.invalid", envIdentidadToken: "  \t",
		envAudiencia: "aud", envEmisor: "iss", "JWKS_URL": "http://j.invalid", "BUS_DRIVER": "memory",
	}
	poner := func() {
		for k, v := range env {
			t.Setenv(k, v)
		}
	}
	poner()
	err := run()
	if err == nil || !strings.Contains(err.Error(), envIdentidadToken) {
		t.Fatalf("token de solo espacios: se esperaba error que nombre %s, obtuvo %v", envIdentidadToken, err)
	}
	// Sin JWT_ISSUER (como core): falla al arrancar nombrando la variable.
	t.Setenv(envEmisor, "")
	if err := run(); err == nil || !strings.Contains(err.Error(), envEmisor) {
		t.Fatalf("sin emisor: se esperaba error que nombre %s, obtuvo %v", envEmisor, err)
	}
}

// jwksDePrueba sirve la clave pública de key bajo kid, como el JWKS del IdP.
func jwksDePrueba(t *testing.T, kid string, key *rsa.PrivateKey) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kid": kid, "kty": "RSA", "alg": "RS256",
		"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// El verificador real de la raíz, con tokens firmados contra un JWKS de prueba:
// acepta el `iss` de JWT_ISSUER y rechaza otro `iss`, el token sin `iss` y el ID
// token de Cognito (`token_use=id`). El token sin `token_use` pasa (Keycloak).
func TestNuevoVerificadorExigeEmisorYAccessToken(t *testing.T) {
	const (
		kid    = "clave-1"
		aud    = "ai27-interno"
		emisor = "https://cognito-idp.us-east-1.amazonaws.com/us-east-1_prueba"
	)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(envAudiencia, aud)
	t.Setenv(envEmisor, emisor)
	v := nuevoVerificador(jwksDePrueba(t, kid, key))

	firmar := func(extra jwt.MapClaims) string {
		c := jwt.MapClaims{"sub": "u1", "rol": "monitorista", "aud": aud, "exp": time.Now().Add(time.Hour).Unix()}
		for k, val := range extra {
			if val == nil {
				delete(c, k)
				continue
			}
			c[k] = val
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
		tok.Header["kid"] = kid
		s, err := tok.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	casos := []struct {
		nombre string
		extra  jwt.MapClaims
		acepta bool
	}{
		{"access token con iss esperado", jwt.MapClaims{"iss": emisor, "token_use": "access"}, true},
		{"sin token_use (Keycloak)", jwt.MapClaims{"iss": emisor}, true},
		{"iss de otro emisor", jwt.MapClaims{"iss": "http://kc/realms/master", "token_use": "access"}, false},
		{"sin iss", jwt.MapClaims{"token_use": "access"}, false},
		{"ID token de Cognito", jwt.MapClaims{"iss": emisor, "token_use": "id"}, false},
	}
	for _, c := range casos {
		t.Run(c.nombre, func(t *testing.T) {
			claims, err := v.VerifyToken(context.Background(), firmar(c.extra))
			if c.acepta && (err != nil || claims.Subject != "u1") {
				t.Fatalf("se esperaba aceptar: %v", err)
			}
			if !c.acepta && err == nil {
				t.Fatal("se esperaba rechazo")
			}
		})
	}
}

// El reemisor de mensajeria no puede compartir cola con el de core
// ("reemisor-broadcast"): una cola durable no se lee desde dos desplegables.
func TestWorkersDelBusReemisorPropioYLatido(t *testing.T) {
	if nombreReemisor == "reemisor-broadcast" {
		t.Fatal("el consumidor del reemisor debe diferir del de core")
	}
	b := memory.Nuevo(registroDelContrato(), memory.Opciones{})
	ws, err := workersDelBus(busdriver.Puertos{Publisher: b, Subscriber: b, Broadcaster: b})
	if err != nil || len(ws) != 2 {
		t.Fatalf("ws=%d err=%v", len(ws), err)
	}
	if ws[1].Name() != "bus-heartbeat" {
		t.Errorf("el segundo worker debe ser el latido, es %q", ws[1].Name())
	}
}

// Sin Broadcaster el módulo no entrega checker y la raíz no arranca (no falla abierto).
func TestRevocacionDelModuloExigeBroadcaster(t *testing.T) {
	m, err := mensajeria.New(mensajeria.Pools{}, mensajeria.Deps{})
	if err != nil {
		t.Fatal(err)
	}
	if c, err := revocacionDelModulo(m); err == nil || c != nil || !strings.Contains(err.Error(), "Broadcaster") {
		t.Fatalf("sin Broadcaster debe fallar: c=%v err=%v", c, err)
	}
	b := memory.Nuevo(registroDelContrato(), memory.Opciones{})
	m, err = mensajeria.New(mensajeria.Pools{}, mensajeria.Deps{Broadcaster: b, Revocacion: revocacionVacia{}})
	if err != nil {
		t.Fatal(err)
	}
	if c, err := revocacionDelModulo(m); err != nil || c == nil {
		t.Fatalf("con Broadcaster y Revocacion debe entregar el checker: %v", err)
	}
}

type revocacionVacia struct{}

func (revocacionVacia) ListarRevocadas(context.Context) ([]string, error)   { return nil, nil }
func (revocacionVacia) ObtenerSesion(context.Context, string) (bool, error) { return false, nil }

// Con aws la difusión es por Redis: sin REDIS_URL el bus no abre, lo dice por
// nombre y no filtra ningún valor de las demás variables.
func TestBusAwsSinRedisURLFalla(t *testing.T) {
	env := map[string]string{
		"BUS_DRIVER": "aws", "BUS_AWS_TEMA_AMPLIA": "arn:aws:sns:x:1:amplia.fifo",
		"BUS_AWS_TEMA_RESTRINGIDA": "arn:aws:sns:x:1:restringida.fifo", "BUS_AWS_COLAS": `{"c":{"url":"SECRETO-URL","dlq_url":"d"}}`,
	}
	_, _, err := busdriver.Abrir(context.Background(), registroDelContrato(), func(k string) string { return env[k] })
	if err == nil || !strings.Contains(err.Error(), "REDIS_URL") || strings.Contains(err.Error(), "SECRETO-URL") {
		t.Fatalf("debe nombrar REDIS_URL sin filtrar valores: %v", err)
	}
}
