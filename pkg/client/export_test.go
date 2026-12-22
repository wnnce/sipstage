package client

import "github.com/wnnce/sipstage/pkg/sipstage"

// DropConnection closes the network connection of a remote session without
// a close handshake, as a network failure would.
func DropConnection(s sipstage.Session) { _ = s.(*session).conn.Load().NetConn().Close() }

// ResolveEndpoints exposes resolveEndpoints for unit tests.
func ResolveEndpoints(raw string) (wsURL, httpBase string) { return resolveEndpoints(raw) }
