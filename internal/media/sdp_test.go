package media

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

const baseOffer = "v=0\r\no=- 1 1 IN IP4 10.0.0.1\r\nc=IN IP4 10.0.0.1\r\nt=0 0\r\n" +
	"m=audio 30000 RTP/AVP 8 0 101\r\na=rtpmap:8 PCMA/8000\r\na=sendrecv\r\n"

func TestParseAudio(t *testing.T) {
	d := parseAudio([]byte(baseOffer))
	assert.Equal(t, audioDesc{addr: "10.0.0.1", port: "30000", profile: "RTP/AVP",
		formats: []string{"8", "0", "101"}, encodings: map[string]string{"8": "PCMA"}, direction: "sendrecv"}, d)

	media := "v=0\r\nc=IN IP4 10.0.0.1\r\nm=audio 4000 RTP/SAVP 0\r\nc=IN IP4 10.0.0.9\r\n" +
		"a=crypto:1 AES_CM_128_HMAC_SHA1_80 inline:KEY\r\na=inactive\r\nm=video 5000 RTP/AVP 96\r\nc=IN IP4 10.0.0.7\r\n"
	d = parseAudio([]byte(media))
	assert.Equal(t, "10.0.0.9", d.addr, "media-level c= wins, other m= sections are ignored")
	assert.Equal(t, "crypto:1 AES_CM_128_HMAC_SHA1_80 inline:KEY", d.crypto)
	assert.Equal(t, "inactive", d.direction)
}

func TestSameMedia(t *testing.T) {
	current := parseAudio([]byte(baseOffer))
	change := func(old, repl string) audioDesc {
		return parseAudio([]byte(strings.Replace(baseOffer, old, repl, 1)))
	}
	assert.Empty(t, sameMedia(current, current, "8"), "a session refresh")
	assert.Empty(t, sameMedia(current, change("8 0 101", "0 8 101"), "8"), "codec order does not matter")
	assert.Contains(t, sameMedia(current, change("30000", "30002"), "8"), "address changed")
	assert.Contains(t, sameMedia(current, change("RTP/AVP", "RTP/SAVP"), "8"), "profile changed")
	assert.Contains(t, sameMedia(current, change("8 0 101", "0 101"), "8"), "no longer offered")
	assert.Empty(t, sameMedia(current, change("a=sendrecv", "a=sendonly"), "8"), "hold is accepted")
	assert.Empty(t, sameMedia(current, change("a=sendrecv", "a=inactive"), "8"), "inactive hold is accepted")
	assert.Contains(t, sameMedia(current, change("a=sendrecv", "a=crypto:1 X inline:NEW\r\na=sendrecv"), "8"), "srtp key")
}

func TestSDPWithDirection(t *testing.T) {
	held := sdpWithDirection([]byte(baseOffer), "sendonly")
	assert.Contains(t, string(held), "o=- 1 2 IN IP4 10.0.0.1", "origin version incremented")
	assert.Equal(t, "sendonly", parseAudio(held).direction)

	resumed := sdpWithDirection(held, "sendrecv")
	assert.Contains(t, string(resumed), "o=- 1 3 IN IP4 10.0.0.1")
	assert.Equal(t, "sendrecv", parseAudio(resumed).direction)
}
