// Package protocol defines the wire codecs between sipstage and remote
// consumers (docs/protocol.md).
//
// Internal code (transport/ws and client) exchanges only protocol-agnostic
// Go values (Command, sipstage.Event, sipstage.AudioFrame). Each Codec
// encapsulates one wire representation (e.g. binary "sipstage.v1" or text JSON
// "sipstage.v1.json") and is selected per WebSocket connection via
// Sec-WebSocket-Protocol.
package protocol

import "github.com/wnnce/sipstage/pkg/sipstage"

// Opcode is the WebSocket message type carrying a wire message.
type Opcode byte

const (
	// OpcodeBinary carries binary WebSocket messages.
	OpcodeBinary Opcode = iota + 1
	// OpcodeText carries UTF-8 text WebSocket messages.
	OpcodeText
)

// Packet is one outgoing WebSocket message. Small framing headers fit inline
// in Head so codecs avoid heap allocations across the Writer interface while
// transports can still write Head and Body with writev without copying Body.
type Packet struct {
	Op      Opcode
	Head    [AudioPrefixSize]byte
	HeadLen int
	Body    []byte
}

// Writer sends one WebSocket message.
type Writer interface {
	Write(p Packet) error
}

// Codec encodes and decodes one wire protocol for a single connection.
// Implementations must be safe for concurrent Write* calls from different
// goroutines (e.g. event pump and audio pump).
type Codec interface {
	// Subprotocol returns the Sec-WebSocket-Protocol token for this codec.
	Subprotocol() string

	// Server side.
	DecodeClient(op Opcode, data []byte) (ClientMessage, error)
	WriteEvent(w Writer, e sipstage.Event) error
	WriteAck(w Writer, id string, result any) error
	WriteError(w Writer, id string, err error) error

	// Client side.
	WriteCommand(w Writer, cmd Command) error
	DecodeServer(op Opcode, data []byte) (ServerMessage, error)

	// Shared (both uplink and downlink audio carry sipstage.AudioFrame).
	WriteAudio(w Writer, f sipstage.AudioFrame) error
}

// Factory constructs a Codec instance for one WebSocket connection.
type Factory func() Codec

// Registry maps Sec-WebSocket-Protocol tokens to Codec factories, preserving
// registration order as server preference.
type Registry struct {
	order     []string
	factories map[string]Factory
}

// NewRegistry returns a Registry preloaded with factories.
func NewRegistry(factories ...Factory) *Registry {
	r := &Registry{factories: make(map[string]Factory, len(factories))}
	for _, f := range factories {
		r.Register(f)
	}
	return r
}

// DefaultRegistry returns the standard registry supporting both binary
// ("sipstage.v1") and JSON text ("sipstage.v1.json") codecs.
func DefaultRegistry() *Registry {
	return NewRegistry(NewBinaryV1, NewJSONV1)
}

// Register adds or replaces a codec factory by its Subprotocol name.
func (r *Registry) Register(f Factory) {
	name := f().Subprotocol()
	if _, exists := r.factories[name]; !exists {
		r.order = append(r.order, name)
	}
	r.factories[name] = f
}

// Subprotocols returns the supported subprotocol names in preference order.
func (r *Registry) Subprotocols() []string {
	out := make([]string, len(r.order))
	copy(out, r.order)
	return out
}

// New creates a Codec for subprotocol, or returns false if unsupported.
func (r *Registry) New(subprotocol string) (Codec, bool) {
	f, ok := r.factories[subprotocol]
	if !ok {
		return nil, false
	}
	return f(), true
}
