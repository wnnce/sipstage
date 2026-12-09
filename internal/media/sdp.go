package media

import (
	"fmt"
	"slices"
	"strings"
)

// audioDesc is what the platform checks in the audio part of an SDP. Full
// parsing and negotiation are diago's; this is only for comparing offers.
type audioDesc struct {
	addr      string            // connection address (media level overrides session level)
	port      string            // m= port
	profile   string            // RTP/AVP, RTP/SAVP, ...
	formats   []string          // payload types, in order
	encodings map[string]string // payload type -> rtpmap encoding name
	direction string            // sendrecv when absent
	crypto    string            // first a=crypto line, "" without SRTP
}

// parseAudio reads the first audio m= section of an SDP.
func parseAudio(sdp []byte) audioDesc {
	var d audioDesc
	inAudio, seenAudio := false, false
	for line := range strings.Lines(string(sdp)) {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "m="):
			inAudio = !seenAudio && strings.HasPrefix(line, "m=audio ")
			if inAudio {
				seenAudio = true
				if f := strings.Fields(strings.TrimPrefix(line, "m=audio ")); len(f) >= 2 {
					d.port, d.profile, d.formats = f[0], f[1], f[2:]
				}
			}
		case strings.HasPrefix(line, "c="):
			if !seenAudio || inAudio {
				if f := strings.Fields(line); len(f) == 3 {
					d.addr = f[2]
				}
			}
		case inAudio && strings.HasPrefix(line, "a=rtpmap:"):
			if pt, enc, ok := strings.Cut(strings.TrimPrefix(line, "a=rtpmap:"), " "); ok {
				name, _, _ := strings.Cut(enc, "/")
				if d.encodings == nil {
					d.encodings = make(map[string]string)
				}
				d.encodings[pt] = name
			}
		case inAudio && strings.HasPrefix(line, "a=crypto:") && d.crypto == "":
			d.crypto = strings.TrimPrefix(line, "a=")
		case inAudio && slices.Contains([]string{"a=sendrecv", "a=sendonly", "a=recvonly", "a=inactive"}, line):
			d.direction = strings.TrimPrefix(line, "a=")
		}
	}
	if d.direction == "" {
		d.direction = "sendrecv"
	}
	return d
}

// sameMedia explains why an offer received inside a call cannot be
// accepted, or returns "" if it keeps the media as negotiated. payloadType
// is the codec in use.
func sameMedia(current, offer audioDesc, payloadType string) string {
	switch {
	case offer.profile != current.profile:
		return fmt.Sprintf("media profile changed from %s to %s", current.profile, offer.profile)
	case offer.addr != current.addr || offer.port != current.port:
		return fmt.Sprintf("media address changed from %s:%s to %s:%s", current.addr, current.port, offer.addr, offer.port)
	case !slices.Contains(offer.formats, payloadType):
		return fmt.Sprintf("codec %s in use is no longer offered", payloadType)
	case offer.direction != "sendrecv":
		return fmt.Sprintf("hold (a=%s) is not supported", offer.direction)
	case offer.crypto != current.crypto:
		return "srtp key changed"
	}
	return ""
}
