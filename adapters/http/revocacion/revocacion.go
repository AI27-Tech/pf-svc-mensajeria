// Package revocacion contiene el adaptador HTTP del puerto mensajeria.RevocacionPort
// con el cliente generado de identidad. Esta arista es SIEMPRE HTTP (DEC-051):
// mensajeria no co-ubica con identidad. Mismo molde que el de pf-svc-realtime.
//
// listarRevocadas y obtenerSesion exigen token de servicio: el doer que inyecta
// la raíz lo agrega. Los errores no llevan la URL ni cabeceras: se reducen a una
// causa genérica que conserva solo la cancelación y el vencimiento del contexto.
package revocacion

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	idclient "github.com/AI27-Tech/pf-pkg-contracts/packages/api-client-go/identidad"
	mensajeria "github.com/AI27-Tech/pf-svc-mensajeria"
)

// RevocacionHTTP implementa mensajeria.RevocacionPort.
type RevocacionHTTP struct {
	cli *idclient.ClientWithResponses
}

var _ mensajeria.RevocacionPort = (*RevocacionHTTP)(nil)

// NewRevocacionHTTP crea el adaptador apuntando a la URL base de identidad.
func NewRevocacionHTTP(baseURL string, doer idclient.HttpRequestDoer) (*RevocacionHTTP, error) {
	opts := []idclient.ClientOption{}
	if doer != nil {
		opts = append(opts, idclient.WithHTTPClient(doer))
	}
	cli, err := idclient.NewClientWithResponses(baseURL, opts...)
	if err != nil {
		return nil, errors.New("mensajeria: crear cliente de identidad: URL base inválida")
	}
	return &RevocacionHTTP{cli: cli}, nil
}

// errSinURL descarta el detalle de red de err (un *url.Error trae la URL) y
// conserva solo si fue por cancelación o vencimiento del contexto.
func errSinURL(op string, err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("mensajeria: %s: %w", op, context.DeadlineExceeded)
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("mensajeria: %s: %w", op, context.Canceled)
	}
	return fmt.Errorf("mensajeria: %s: no se pudo contactar a identidad", op)
}

// ListarRevocadas recorre la paginación de /sesiones/revocadas y devuelve todos
// los sesion_id con tombstone vigente (snapshot inicial, ADR 26 §4). Cada página
// tiene el presupuesto de mensajeria.PresupuestoRevocacion.
func (a *RevocacionHTTP) ListarRevocadas(ctx context.Context) ([]string, error) {
	var ids []string
	var cursor *idclient.Cursor
	for {
		ctxPag, cancel := context.WithTimeout(ctx, mensajeria.PresupuestoRevocacion)
		resp, err := a.cli.ListarSesionesRevocadasWithResponse(ctxPag, &idclient.ListarSesionesRevocadasParams{Cursor: cursor})
		cancel()
		if err != nil {
			return nil, errSinURL("listar sesiones revocadas", err)
		}
		if resp.StatusCode() != http.StatusOK || resp.JSON200 == nil {
			return nil, fmt.Errorf("mensajeria: listar sesiones revocadas: estado %d", resp.StatusCode())
		}
		for _, r := range resp.JSON200.Items {
			ids = append(ids, r.SesionId.String())
		}
		sig := resp.JSON200.CursorSiguiente
		if sig == nil || *sig == "" {
			return ids, nil
		}
		// Un cursor repetido sería un ciclo infinito en el arranque.
		if cursor != nil && string(*cursor) == *sig {
			return nil, errors.New("mensajeria: listar sesiones revocadas: identidad repitió el cursor")
		}
		c := idclient.Cursor(*sig)
		cursor = &c
	}
}

// ObtenerSesion consulta el estado durable de UNA sesión tras 15 s sin frescura
// del canal (ADR 26 §5). Una sesión inexistente (404) se trata como no revocada;
// la proyección falla cerrado ante cualquier error.
func (a *RevocacionHTTP) ObtenerSesion(ctx context.Context, sesionID string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, mensajeria.PresupuestoRevocacion)
	defer cancel()

	var id idclient.Id
	if err := id.UnmarshalText([]byte(sesionID)); err != nil {
		return false, errors.New("mensajeria: obtener sesión: sesion_id no es un UUID válido")
	}
	resp, err := a.cli.ObtenerSesionWithResponse(ctx, id)
	if err != nil {
		return false, errSinURL("obtener sesión", err)
	}
	switch {
	case resp.StatusCode() == http.StatusOK && resp.JSON200 != nil:
		return resp.JSON200.Revocada, nil
	case resp.StatusCode() == http.StatusNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("mensajeria: obtener sesión: estado %d", resp.StatusCode())
	}
}
