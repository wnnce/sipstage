package engine

import (
	"log/slog"

	"github.com/wnnce/sipstage/internal/engine/port"
)

// Deps are the collaborators of the engine. Media is required; the rest
// disable their feature when nil.
type Deps struct {
	Media      port.MediaFactory
	Dialer     port.Dialer
	Registrar  port.Registrar
	Assets     port.AssetStore
	Recordings port.RecordingStore
	Observer   port.Observer
	Logger     *slog.Logger
}
