// Arnés de extremo a extremo de la revocación de sesión (E0-T14 1b, ADR 26):
// levanta DOS réplicas del binario real cmd/mensajeria contra moto (SNS/SQS),
// Redis y Postgres reales, con una identidad falsa (JWKS, snapshot de revocadas,
// obtenerSesion, alcances). No es una prueba de `go test`: es un módulo aparte y
// se corre a mano. Ver README.md. Los valores de abajo (token de servicio, claves
// RSA generadas al vuelo) son descartables y solo viven en este proceso.
package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/golang-jwt/jwt/v5"

	"github.com/AI27-Tech/pf-pkg-contracts/packages/api-client-go/registro"
	"github.com/AI27-Tech/pf-pkg-platform-go/bus"
	busdriver "github.com/AI27-Tech/pf-pkg-platform-go/bus/driver"
)

const (
	tokenServicio = "token-de-servicio-e2e"
	iss, aud      = "https://iss.e2e", "aud-e2e"
	nombreReemis  = "mensajeria-reemisor-broadcast"
	sesionViva    = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	sesionMuerta  = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	sesionSnap    = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	sesionFallbk  = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
)

var fallos int
var procs []*exec.Cmd

func matar() {
	for _, p := range procs {
		_ = p.Process.Kill()
	}
}

func check(ok bool, f string, a ...any) {
	m := fmt.Sprintf(f, a...)
	if ok {
		fmt.Println("OK   ", m)
		return
	}
	fallos++
	fmt.Println("FALLA", m)
}

func main() {
	ctx := context.Background()
	key, _ := rsa.GenerateKey(rand.Reader, 2048)

	// --- identidad falsa ---
	var retenerSnapshot atomic.Bool
	var identidadCaida atomic.Bool
	var sinToken atomic.Int32
	var revocadasDurables sync.Map // sesion → true (lo que "identidad" sabe)
	revocadasDurables.Store(sesionSnap, true)
	var consultasObtener atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kid": "k1", "kty": "RSA", "alg": "RS256", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	protegido := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+tokenServicio {
				sinToken.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(401)
				fmt.Fprint(w, `{"codigo":"no_autorizado","mensaje":"x"}`)
				return
			}
			if identidadCaida.Load() {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(503)
				fmt.Fprint(w, `{"codigo":"degradado","mensaje":"x"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			h(w, r)
		}
	}
	mux.HandleFunc("/api/v1/sesiones/revocadas", protegido(func(w http.ResponseWriter, _ *http.Request) {
		for retenerSnapshot.Load() {
			time.Sleep(50 * time.Millisecond)
		}
		items := []map[string]string{}
		revocadasDurables.Range(func(k, _ any) bool {
			items = append(items, map[string]string{"sesion_id": k.(string), "revocada_en": "2026-12-01T00:00:00Z", "expira_en": "2027-12-01T00:00:00Z"})
			return true
		})
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "cursor_siguiente": nil})
	}))
	mux.HandleFunc("/api/v1/sesiones/", protegido(func(w http.ResponseWriter, r *http.Request) {
		consultasObtener.Add(1)
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/sesiones/")
		_, rev := revocadasDurables.Load(id)
		_ = json.NewEncoder(w).Encode(map[string]any{"sesion_id": id, "revocada": rev})
	}))
	mux.HandleFunc("/api/v1/alcances", protegido(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}, "cursor_siguiente": nil})
	}))
	ident := httptest.NewServer(mux)
	defer ident.Close()

	// --- infraestructura de bus en moto ---
	cfg, err := config.LoadDefaultConfig(ctx)
	must(err)
	sc, qc := sns.NewFromConfig(cfg), sqs.NewFromConfig(cfg)
	sufijo := fmt.Sprintf("%d", time.Now().UnixNano()%1_000_000_000)
	attrs := map[string]string{"FifoTopic": "true", "ContentBasedDeduplication": "false"}
	amplia, err := sc.CreateTopic(ctx, &sns.CreateTopicInput{Name: awssdk.String("e2e-amplia-" + sufijo + ".fifo"), Attributes: attrs})
	must(err)
	restr, err := sc.CreateTopic(ctx, &sns.CreateTopicInput{Name: awssdk.String("e2e-restr-" + sufijo + ".fifo"), Attributes: attrs})
	must(err)
	colas := map[string]map[string]string{}
	for _, n := range []string{"mensajeria-catalogos", "mensajeria-conversacion-habilitada", "mensajeria-conversacion-cerrada",
		"mensajeria-conversacion-solicitud", "mensajeria-roles", "mensajeria-alcance", nombreReemis} {
		dlq, err := qc.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: awssdk.String(n + "-dlq-" + sufijo + ".fifo"), Attributes: map[string]string{"FifoQueue": "true"}})
		must(err)
		q, err := qc.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: awssdk.String(n + "-" + sufijo + ".fifo"), Attributes: map[string]string{"FifoQueue": "true", "VisibilityTimeout": "5"}})
		must(err)
		at, err := qc.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{QueueUrl: q.QueueUrl, AttributeNames: []sqstypes.QueueAttributeName{sqstypes.QueueAttributeNameQueueArn}})
		must(err)
		_, err = sc.Subscribe(ctx, &sns.SubscribeInput{TopicArn: amplia.TopicArn, Protocol: awssdk.String("sqs"),
			Endpoint: awssdk.String(at.Attributes["QueueArn"]), Attributes: map[string]string{"RawMessageDelivery": "true"}})
		must(err)
		colas[n] = map[string]string{"url": awssdk.ToString(q.QueueUrl), "dlq_url": awssdk.ToString(dlq.QueueUrl)}
	}
	colasJSON, _ := json.Marshal(colas)

	// --- productor de sesion.revocada (hace de outbox de identidad) ---
	reg := bus.NuevoRegistry(func() []bus.TipoRegistrado {
		var r []bus.TipoRegistrado
		for _, t := range registro.Tipos {
			r = append(r, bus.TipoRegistrado{Tipo: t.Tipo, Version: int(t.Version)})
		}
		return r
	}())
	envBus := map[string]string{"BUS_DRIVER": "aws", "BUS_AWS_TEMA_AMPLIA": awssdk.ToString(amplia.TopicArn),
		"BUS_AWS_TEMA_RESTRINGIDA": awssdk.ToString(restr.TopicArn), "BUS_AWS_COLAS": string(colasJSON)}
	prod, cerrar, err := busdriver.Abrir(ctx, reg, func(k string) string { return envBus[k] }, busdriver.SinDifusion())
	must(err)
	defer cerrar()

	token := func(sesion string) string {
		t := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
			"sub": "99999999-9999-4999-8999-999999999999", "iss": iss, "aud": aud, "exp": time.Now().Add(time.Hour).Unix(),
			"sesion_id": sesion, "audiencia": "Interno", "rol": "monitorista",
		})
		t.Header["kid"] = "k1"
		s, err := t.SignedString(key)
		must(err)
		return s
	}
	llamar := func(puerto int, sesion string) int {
		req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/api/v1/bandeja/trabajo", puerto), nil)
		req.Header.Set("Authorization", "Bearer "+token(sesion))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return -1
		}
		// 401 por revocación = el middleware; cualquier otro 401 sería del handler.
		if resp.StatusCode == 401 {
			b := make([]byte, 200)
			n, _ := resp.Body.Read(b)
			if !strings.Contains(string(b[:n]), "sesión revocada") {
				resp.Body.Close()
				return 4010
			}
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	ready := func(puerto int) int {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/ready", puerto))
		if err != nil {
			return -1
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	esperar := func(max time.Duration, f func() bool) (time.Duration, bool) {
		t0 := time.Now()
		for time.Since(t0) < max {
			if f() {
				return time.Since(t0), true
			}
			time.Sleep(100 * time.Millisecond)
		}
		return time.Since(t0), false
	}

	// --- réplicas del binario real ---
	env := append(os.Environ(),
		"DB_MENSAJERIA_CHAT_URL="+os.Getenv("E2E_DB_URL"), "DB_MENSAJERIA_DESPACHO_URL="+os.Getenv("E2E_DB_URL"),
		"CATALOGOS_BASE_URL="+ident.URL, "IDENTIDAD_BASE_URL="+ident.URL, "IDENTIDAD_SERVICE_TOKEN="+tokenServicio,
		"JWKS_URL="+ident.URL+"/jwks", "JWT_AUDIENCE="+aud, "JWT_ISSUER="+iss, "SERVICE_NAME=mensajeria-e2e",
		"BUS_DRIVER=aws", "BUS_AWS_TEMA_AMPLIA="+envBus["BUS_AWS_TEMA_AMPLIA"], "BUS_AWS_TEMA_RESTRINGIDA="+envBus["BUS_AWS_TEMA_RESTRINGIDA"],
		"BUS_AWS_COLAS="+string(colasJSON))
	lanzar := func(puerto int) *exec.Cmd {
		c := exec.Command(os.Getenv("E2E_BIN"))
		c.Env = append(env, fmt.Sprintf("HTTP_ADDR=127.0.0.1:%d", puerto))
		c.Stdout, c.Stderr = nil, nil
		if os.Getenv("E2E_LOG") != "" {
			f, _ := os.Create(fmt.Sprintf("%s.%d", os.Getenv("E2E_LOG"), puerto))
			c.Stdout, c.Stderr = f, f
		}
		must(c.Start())
		procs = append(procs, c)
		return c
	}

	// Réplica A arranca con el snapshot retenido: debe estar not-ready.
	retenerSnapshot.Store(true)
	a := lanzar(18081)
	defer func() { _ = a.Process.Kill() }()
	_, _ = esperar(10*time.Second, func() bool { return ready(18081) != -1 })
	// 2 s y no más: el primer latido llega a los 5 s del arranque y volvería fresca
	// a la réplica antes de la comprobación de abajo.
	time.Sleep(2 * time.Second)
	check(ready(18081) == 503, "A: /ready = 503 mientras el snapshot no converge (obtuve %d)", ready(18081))
	// Sin converger ni señal del canal la réplica no se da por fresca: un token
	// revocado que llegue directo al puerto se rechaza por el fallback a identidad.
	consultasSinConverger := consultasObtener.Load()
	check(llamar(18081, sesionSnap) == 401 && consultasObtener.Load() > consultasSinConverger,
		"A sin converger: sesión revocada = 401 por fallback, no por proyección fresca")
	retenerSnapshot.Store(false)
	d, ok := esperar(20*time.Second, func() bool { return ready(18081) == 200 })
	check(ok, "A: /ready = 200 tras converger el snapshot (%s)", d.Round(time.Millisecond))
	b := lanzar(18082)
	defer func() { _ = b.Process.Kill() }()
	_, ok = esperar(30*time.Second, func() bool { return ready(18082) == 200 })
	check(ok, "B: /ready = 200 tras arrancar")
	check(sinToken.Load() == 0, "identidad nunca vio una llamada sin el token de servicio (%d sin token)", sinToken.Load())

	// Snapshot: una sesión revocada ANTES de arrancar se rechaza en ambas.
	check(llamar(18081, sesionSnap) == 401 && llamar(18082, sesionSnap) == 401, "snapshot: sesión revocada previa = 401 en A y B")
	check(llamar(18081, sesionViva) != 401 && llamar(18082, sesionViva) != 401, "sesión viva pasa el middleware en A y B (A=%d B=%d)", llamar(18081, sesionViva), llamar(18082, sesionViva))
	check(llamar(18081, sesionMuerta) != 401 && llamar(18082, sesionMuerta) != 401, "antes de revocar, la sesión 'muerta' aún pasa")

	// Una réplica nueva no es fresca hasta su primera señal del canal (latido de
	// 5 s); antes de eso consulta a identidad. Se espera un latido para medir la
	// ruta de la difusión y no la del fallback.
	time.Sleep(6 * time.Second)

	// Revocar por evento durable: identidad publica sesion.revocada.
	t0 := time.Now()
	consultasAntes := consultasObtener.Load()
	revocadasDurables.Store(sesionMuerta, true)
	must(prod.Publisher.Publish(ctx, bus.Sobre{EventoID: "rev-" + sufijo, Tipo: "sesion.revocada", Version: 1, AgregadoID: sesionMuerta,
		OcurridoEn: time.Now().UTC(), Payload: []byte(fmt.Sprintf(`{"sesion_id":%q,"revocada_en":"2026-12-01T00:00:00Z","expira_en":"2027-12-01T00:00:00Z"}`, sesionMuerta))}))
	_, okA := esperar(30*time.Second, func() bool { return llamar(18081, sesionMuerta) == 401 })
	dA := time.Since(t0)
	_, okB := esperar(30*time.Second, func() bool { return llamar(18082, sesionMuerta) == 401 })
	dB := time.Since(t0)
	check(okA && okB && time.Since(t0) < 30*time.Second, "revocación por evento: 401 en A tras %s y en B tras %s desde el commit (límite 30 s)", dA.Round(time.Millisecond), dB.Round(time.Millisecond))
	check(consultasObtener.Load() == consultasAntes, "el rechazo vino de la difusión, no del fallback (0 consultas a obtenerSesion)")
	check(llamar(18081, sesionViva) != 401 && llamar(18082, sesionViva) != 401, "la sesión viva sigue pasando tras la revocación de otra")

	// Reinicio de B: no rehabilita la sesión revocada (snapshot la trae).
	_ = b.Process.Kill()
	_, _ = b.Process.Wait()
	b = lanzar(18082)
	_, ok = esperar(30*time.Second, func() bool { return ready(18082) == 200 })
	check(ok && llamar(18082, sesionMuerta) == 401, "tras reiniciar B, la sesión revocada sigue rechazada")

	// Canal obsoleto: se detiene Redis; tras 15 s sin latido, fallback a identidad.
	redisCtr := os.Getenv("E2E_REDIS_CONTAINER")
	if redisCtr == "" {
		redisCtr = "redis-1b"
	}
	must(exec.Command("docker", "pause", redisCtr).Run())
	reanudarRedis := func() { _ = exec.Command("docker", "unpause", redisCtr).Run() }
	defer reanudarRedis()
	fmt.Println("... Redis detenido; esperando 20 s para que el canal quede obsoleto")
	time.Sleep(20 * time.Second)
	check(ready(18081) == 200 && ready(18082) == 200, "Redis pausado: /ready sigue 200 en A y B (obtuve %d y %d)", ready(18081), ready(18082))
	antes := consultasObtener.Load()
	revocadasDurables.Store(sesionFallbk, true) // revocada solo en identidad: el canal no pudo avisar
	check(llamar(18081, sesionFallbk) == 401, "canal obsoleto: sesión revocada solo en identidad = 401 por fallback")
	check(llamar(18081, sesionViva) != 401, "canal obsoleto: sesión viva pasa si identidad confirma vigencia")
	check(consultasObtener.Load() > antes, "el fallback consultó obtenerSesion (%d consultas)", consultasObtener.Load()-antes)
	identidadCaida.Store(true)
	check(llamar(18081, sesionViva) == 401, "canal obsoleto + identidad caída = 401 (fail-closed)")
	identidadCaida.Store(false)

	reanudarRedis()
	time.Sleep(2 * time.Second)
	check(ready(18081) == 200 && ready(18082) == 200, "tras unpause de Redis: /ready sigue 200 en A y B (obtuve %d y %d)", ready(18081), ready(18082))

	if fallos > 0 {
		fmt.Printf("\n%d comprobaciones fallaron\n", fallos)
		reanudarRedis() // os.Exit no corre los defer
		matar()
		os.Exit(1)
	}
	matar()
	fmt.Println("\ntodas las comprobaciones pasaron")
}

func must(err error) {
	if err != nil {
		fmt.Println("error fatal:", err)
		matar()
		os.Exit(2)
	}
}
