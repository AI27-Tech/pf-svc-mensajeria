package consumidores

import (
	"strings"
	"testing"
)

// TestNoConsumeCondicionesDelViaje fija que mensajeria no consume
// viaje.condicion_abierta/_cerrada. Con SIN_SENAL (DEC-166, operacion v0.1.26)
// esos eventos ya tienen productor; si se suscribieran sin filtrar por tipo de
// condición, SIN_SENAL se trataría como incidencia en la conversación y la bandeja.
func TestNoConsumeCondicionesDelViaje(t *testing.T) {
	for _, tipo := range TiposViajeContratados {
		if strings.HasPrefix(tipo, "viaje.condicion_") {
			t.Fatalf("%s está suscrito: habría que filtrar SIN_SENAL antes de actuar", tipo)
		}
	}
}
