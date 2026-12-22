package app

import (
	"github.com/wnnce/sipstage/internal/engine/port"
	"github.com/wnnce/sipstage/internal/media"
	"github.com/wnnce/sipstage/internal/sip"
	"github.com/wnnce/sipstage/internal/store"
)

// The adapters wired here implement the engine's ports.
var (
	_ port.InboundDialog  = (*sip.Dialog)(nil)
	_ port.OutboundDialog = (*sip.OutDialog)(nil)
	_ port.Dialer         = (*sip.Server)(nil)
	_ port.Registrar      = (*sip.Server)(nil)
	_ port.MediaFactory   = (*media.Factory)(nil)
	_ port.Media          = (*media.Session)(nil)
	_ port.AssetStore     = (*store.Assets)(nil)
	_ port.RecordingStore = (*store.Recordings)(nil)
	_ port.Observer       = (*store.History)(nil)
)
