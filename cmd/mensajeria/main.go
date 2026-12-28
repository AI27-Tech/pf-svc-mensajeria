// Command mensajeria es la RAÍZ DE PRODUCCIÓN del deployable `mensajeria` (ADR
// 17/29, DEC-050 #2): el mismo cableado HTTP que cmd/api MÁS los Workers()
// embebidos del módulo, arrancados aquí (cmd/api no los arranca). El readiness
// del proceso incluye la convergencia de los workers (p. ej. tombstones de
// revocación, ADR 26) vía health.Registry.
//
// Cableado (E0-T14 paso 1a, DEC-182): abre los dos pools de svc_mensajeria,
// el adaptador HTTP a catalogos y a identidad (listarAlcances), el bus real
// según BUS_DRIVER (bus/driver, DEC-150 #3) y verifica los tokens con el JWKS.
// El almacenamiento de objetos real (adjuntos) sigue en espera de ADR 32.
//
// Revocación de sesión (E0-T14 paso 1b, ADR 26): el reemisor convierte el evento
// durable sesion.revocada en difusión por Redis a todas las réplicas, cada una
// con su proyección de tombstones, snapshot al arrancar y fallback a identidad.
//
// NO DESPLEGAR todavía: falta el token de servicio real (hoy es estático, atajo
// declarado; E0-T11 y E4). El paso 2 de E0-T14, donde core deja de componer
// mensajeria, ya está hecho: core la llama por HTTP (MENSAJERIA_BASE_URL). Ver
// docs/historias-tecnicas/v1/E0-fundamentos-plataforma.md y el README.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/AI27-Tech/pf-pkg-contracts/packages/api-client-go/registro"
	"github.com/AI27-Tech/pf-pkg-platform-go/auth"
	"github.com/AI27-Tech/pf-pkg-platform-go/bus"
	busdriver "github.com/AI27-Tech/pf-pkg-platform-go/bus/driver"
	"github.com/AI27-Tech/pf-pkg-platform-go/config"
	"github.com/AI27-Tech/pf-pkg-platform-go/observability"
	"github.com/AI27-Tech/pf-pkg-platform-go/pgxpool"
	"github.com/AI27-Tech/pf-pkg-platform-go/server"
	"github.com/AI27-Tech/pf-pkg-platform-go/worker"
	mensajeria "github.com/AI27-Tech/pf-svc-mensajeria"
	catalogoshttp "github.com/AI27-Tech/pf-svc-mensajeria/adapters/http/catalogos"
	identidadhttp "github.com/AI27-Tech/pf-svc-mensajeria/adapters/http/identidad"
	revocacionhttp "github.com/AI27-Tech/pf-svc-mensajeria/adapters/http/revocacion"
)

const (
	envDBChat        = "DB_MENSAJERIA_CHAT_URL"
	envDBDespacho    = "DB_MENSAJERIA_DESPACHO_URL"
	envCatalogosBase = "CATALOGOS_BASE_URL"
	envIdentidadBase = "IDENTIDAD_BASE_URL"
	// envIdentidadToken es el token de servicio de las llamadas a identidad.
	envIdentidadToken = "IDENTIDAD_SERVICE_TOKEN"
	// envAudiencia es la audiencia técnica (`aud`) que todo token debe cumplir;
	// mismo nombre que usan core y realtime.
	envAudiencia = "JWT_AUDIENCE"
	// envEmisor es el `iss` esperado de todo token; mismo nombre y semántica
	// que core (JWT_ISSUER, obligatoria, sin valor por omisión).
	envEmisor = "JWT_ISSUER"
	// nombreReemisor es el consumidor durable del reemisor de sesion.revocada. DEBE
	// diferir del de core ("reemisor-broadcast"): una cola durable no puede leerse
	// desde dos desplegables.
	nombreReemisor = "mensajeria-reemisor-broadcast"
	// envDisponibleMinutos es N de DEC-128 en minutos; vacío o inválido, 30.
	envDisponibleMinutos = "MENSAJERIA_DISPONIBLE_MINUTOS"
)

func main() {
	if err := run(); err != nil {
		slog.Error("mensajeria terminó con error", slog.Any("error", err))
		os.Exit(1)
	}
}

func run() error {
	ctx := context.Background()

	requeridas := []string{envDBChat, envDBDespacho, envCatalogosBase, envIdentidadBase, envIdentidadToken, envAudiencia, envEmisor, config.EnvJWKSURL}
	requeridas = append(requeridas, variablesDelBus(os.Getenv)...)
	cfg, err := config.Load(requeridas...)
	if err != nil {
		return err
	}
	// config.Load solo rechaza vacío: un token de solo espacios llegaría a identidad
	// como «Bearer » y daría 401 tras el arranque. Se nombra la variable, nunca el valor.
	if strings.TrimSpace(os.Getenv(envIdentidadToken)) == "" {
		return fmt.Errorf("%s no puede estar vacía ni de solo espacios", envIdentidadToken)
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger) // los workers de los módulos (p. ej. el reintento de revocación) loguean por el default
	logger.Info("arrancando mensajeria (raíz de producción)", slog.String("service", cfg.ServiceName))

	shutdownOtel, err := observability.Init(ctx, observability.Config{
		ServiceName: cfg.ServiceName,
		ExporterURL: cfg.OtelExporterURL,
	})
	if err != nil {
		logger.Warn("observabilidad no inicializada", slog.Any("error", err))
	} else {
		defer func() { _ = shutdownOtel(context.Background()) }()
	}

	poolChat, err := pgxpool.New(ctx, "svc_mensajeria", os.Getenv(envDBChat))
	if err != nil {
		return err
	}
	defer poolChat.Close()

	poolDespacho, err := pgxpool.New(ctx, "svc_mensajeria", os.Getenv(envDBDespacho))
	if err != nil {
		return err
	}
	defer poolDespacho.Close()

	// Las migraciones NO se aplican aquí (DEC-096): el bootstrap de esquema, rol
	// y grants corre como un paso de despliegue aparte, en `cmd/migrate`, con
	// credencial administrativa. mensajeria arranca con su rol de app de
	// privilegio mínimo y asume la base migrada (I1: el proceso del servicio
	// nunca porta CREATE SCHEMA/CREATE ROLE). Los pools hacen ping arriba; una
	// base sin migrar falla ahí de forma observable.

	cat, err := catalogoshttp.NewCatalogosHTTP(os.Getenv(envCatalogosBase), nil)
	if err != nil {
		return err
	}

	// Alcances y revocación por HTTP hacia identidad (DEC-149 #20, DEC-051): ambos
	// exigen token de servicio, el mismo doer.
	doer := nuevoDoerConToken(os.Getenv(envIdentidadToken), nil)
	alcances, err := identidadhttp.NewAlcancesHTTP(os.Getenv(envIdentidadBase), doer)
	if err != nil {
		return err
	}
	revocacion, err := revocacionhttp.NewRevocacionHTTP(os.Getenv(envIdentidadBase), doer)
	if err != nil {
		return err
	}

	// Bus real según BUS_DRIVER, con difusión a las réplicas (con aws, REDIS_URL).
	puertos, cerrarBus, err := busdriver.Abrir(ctx, registroDelContrato(), os.Getenv)
	if err != nil {
		return fmt.Errorf("abrir el bus: %w", err)
	}
	defer cerrarBus()

	// Verificación local de JWT contra el JWKS del IdP (ADR 26): firma,
	// expiración, `aud` e `iss`; la revocación la aplica el RevocationChecker del módulo.
	verificador := auth.NewVerifier(cfg.JWKSURL, os.Getenv(envAudiencia), 0)
	autenticador := verificadorConEmisor{Authenticator: verificador, emisor: os.Getenv(envEmisor)}

	mod, err := mensajeria.New(
		mensajeria.Pools{Chat: poolChat, Despacho: poolDespacho},
		mensajeria.Deps{Catalogos: cat, Alcances: alcances, Revocacion: revocacion, Broadcaster: puertos.Broadcaster, VentanaDisponible: ventanaDisponible(), Publisher: puertos.Publisher, Subscriber: puertos.Subscriber},
	)
	if err != nil {
		return err
	}

	chequeo, err := revocacionDelModulo(mod)
	if err != nil {
		return err
	}
	srv := server.New(cfg.HTTPAddr, server.WithLogger(logger))
	montarProtegidas(srv.Mux(), mod.Routes, autenticador, chequeo)
	srv.Registry().RegisterCheck("db_chat", poolChat.CheckFunc())
	srv.Registry().RegisterCheck("db_despacho", poolDespacho.CheckFunc())

	// Arrancar los Workers() embebidos (ADR 29). Corren hasta que se cancele el
	// contexto del grupo; su readiness (incluida la convergencia de
	// mensajeria-alcance) se registra en el mismo health.Registry. Sin los workers
	// del bus (reemisor y latido, ADR 29 §3) se agregan abajo.
	workersCtx, cancelWorkers := context.WithCancel(ctx)
	defer cancelWorkers()
	verificador.IniciarRefrescoProactivo(workersCtx)
	workers := mod.Workers()
	busWorkers, err := workersDelBus(puertos)
	if err != nil {
		return err
	}
	workers = append(workers, busWorkers...)
	workersListos := make(chan error, 1)
	go func() {
		err := worker.RunGroup(workersCtx, srv.Registry(), workers...)
		if err != nil {
			// Se loguea al ocurrir: si un worker cae en caliente, el proceso sigue
			// sirviendo y /ready es la única otra señal.
			logger.Error("grupo de workers terminó con error", slog.Any("error", err))
		}
		workersListos <- err
	}()
	logger.Info("workers embebidos arrancados", slog.Int("n", len(workers)))

	srv.MarkReady()
	errServidor := srv.Start(ctx) // bloquea hasta señal

	// Cierre ordenado: drenar los workers antes de que los defer cierren el bus y los pools.
	cancelWorkers()
	return errors.Join(errServidor, <-workersListos)
}

// workersDelBus son los del bus en la raíz (ADR 29 §3), como en core: el
// reemisor convierte el durable sesion.revocada en difusión a todas las réplicas
// y el latido mantiene viva la señal de frescura del canal. Con N réplicas, los N
// reemisores compiten por el mismo consumidor durable: cada revocación la reemite
// una sola y la difusión la entrega a todas.
func workersDelBus(p busdriver.Puertos) ([]worker.Worker, error) {
	reemisor, err := bus.NuevoReemisor(p.Subscriber, p.Broadcaster, nombreReemisor, bus.SensibilidadAmplia, []string{"sesion.revocada"})
	if err != nil {
		return nil, fmt.Errorf("construir reemisor de revocación: %w", err)
	}
	return []worker.Worker{reemisor, bus.NuevoEmisorHeartbeat(p.Broadcaster, 0)}, nil // 0 = 5 s
}

// variablesDelBus son las variables que se exigen al arrancar para el bus: solo
// NATS_URL, y solo con el driver por defecto (nats). Con aws o memory,
// busdriver.Abrir valida y lista las suyas sin imprimir sus valores.
func variablesDelBus(getenv func(string) string) []string {
	if d := strings.TrimSpace(getenv(busdriver.EnvDriver)); d == "" || d == "nats" {
		return []string{busdriver.EnvNATSURL}
	}
	return nil
}

// registroDelContrato traduce registro.Tipos (api-client-go) al bus.Registry.
// Replica pf-svc-core/internal/busregistry: mensajeria no puede importar core.
func registroDelContrato() bus.Registry {
	registrados := make([]bus.TipoRegistrado, 0, len(registro.Tipos))
	for _, t := range registro.Tipos {
		registrados = append(registrados, bus.TipoRegistrado{Tipo: t.Tipo, Version: int(t.Version)})
	}
	return bus.NuevoRegistry(registrados)
}

// revocacionDelModulo exige el RevocationChecker del módulo: sin él un token
// revocado seguiría válido, así que no se arranca.
func revocacionDelModulo(mod *mensajeria.Module) (auth.RevocationChecker, error) {
	chequeo := mod.Revocacion()
	if chequeo == nil {
		return nil, errors.New("el bus no entregó Broadcaster: no se puede aplicar la revocación de sesiones")
	}
	return chequeo, nil
}

// montarProtegidas monta las rutas del módulo (todas bajo /api/) detrás del
// middleware de autenticación. /health y /ready quedan fuera: no exigen token.
func montarProtegidas(mux *http.ServeMux, rutas func(*http.ServeMux), a auth.Authenticator, rev auth.RevocationChecker) {
	api := http.NewServeMux()
	rutas(api)
	mux.Handle("/api/", auth.Middleware(a, rev)(api))
}

// verificadorConEmisor rechaza el token cuyo `iss` no es el emisor esperado.
// Copia de pf-svc-core/cmd/core/auth_prod.go (mensajeria no puede importar core).
// shortcut: auth.Verifier de platform-go v0.1.17 no valida `iss`; mover esta
// guarda a platform-go cuando su verificador la ofrezca.
type verificadorConEmisor struct {
	auth.Authenticator
	emisor string
}

func (v verificadorConEmisor) VerifyToken(ctx context.Context, token string) (*auth.Claims, error) {
	c, err := v.Authenticator.VerifyToken(ctx, token)
	if err != nil {
		return nil, err
	}
	if iss, _ := c.Raw["iss"].(string); iss != v.emisor {
		return nil, errors.New("auth: emisor del token inesperado")
	}
	return c, nil
}

// doerConToken agrega el token de servicio a cada petición hacia identidad.
// shortcut: token estático por variable de entorno, reemplazar por client credentials de Cognito (E0-T11/E4).
// El token no se registra ni viaja en los errores: http.Client solo reporta método y URL.
type doerConToken struct {
	token string
	next  interface {
		Do(*http.Request) (*http.Response, error)
	}
}

func nuevoDoerConToken(token string, next *http.Client) doerConToken {
	if next == nil {
		next = &http.Client{Timeout: 10 * time.Second}
	}
	return doerConToken{token: strings.TrimSpace(token), next: next}
}

func (d doerConToken) Do(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context()) // un RoundTripper no debe mutar la petición original
	r.Header.Set("Authorization", "Bearer "+d.token)
	return d.next.Do(r)
}

// ventanaDisponible lee N (DEC-128) del entorno, en minutos.
func ventanaDisponible() time.Duration {
	return time.Duration(config.GetEnvInt(envDisponibleMinutos, 30)) * time.Minute
}
