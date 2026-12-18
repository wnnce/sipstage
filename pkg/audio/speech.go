package audio

import (
	"fmt"
	"math"
	"time"
)

// SpeechConfig controls SpeechDetector. Every field is chosen by the caller;
// the detector applies no policy of its own.
type SpeechConfig struct {
	// ThresholdDBFS is the frame level at or above which a frame counts as active.
	ThresholdDBFS float64 `json:"threshold_dbfs"`
	// MinSpeech is how long activity must last before speech is declared.
	MinSpeech time.Duration `json:"min_speech"`
	// MinSilence is how long inactivity must last before speech is declared over.
	MinSilence time.Duration `json:"min_silence"`
}

// DefaultSpeechConfig suits telephone speech: G.711 "silence" from media
// servers decodes to roughly -72 dBFS, well below the -45 dBFS threshold.
func DefaultSpeechConfig() SpeechConfig {
	return SpeechConfig{ThresholdDBFS: -45, MinSpeech: 60 * time.Millisecond, MinSilence: 400 * time.Millisecond}
}

// Validate reports unusable settings.
func (c SpeechConfig) Validate() error {
	switch {
	case c.ThresholdDBFS >= 0 || c.ThresholdDBFS < SilenceDBFS:
		return fmt.Errorf("audio: threshold_dbfs must be in [%v, 0), got %v", SilenceDBFS, c.ThresholdDBFS)
	case c.MinSpeech < 0 || c.MinSilence < 0:
		return fmt.Errorf("audio: min_speech and min_silence must not be negative")
	}
	return nil
}

// SpeechEdge is a transition reported by SpeechDetector.
type SpeechEdge struct {
	// Start is true when speech begins and false when it ends.
	Start bool
	// At is the offset of the first frame of the run that caused the edge.
	At time.Duration
	// LevelDBFS is the level of the frame that confirmed the edge.
	LevelDBFS float64
}

// SpeechDetector turns a stream of frames into speech start/stop edges with
// hysteresis: a state change needs a run of MinSpeech active frames (or
// MinSilence inactive frames), and the edge is stamped at the run's first frame.
type SpeechDetector struct {
	cfg          SpeechConfig
	threshMeanSq float64 // precomputed 10^(ThresholdDBFS/10) * 32768^2
	speaking     bool
	run          time.Duration
	runStart     time.Duration
}

// NewSpeechDetector returns a detector in the silent state.
func NewSpeechDetector(cfg SpeechConfig) *SpeechDetector {
	return &SpeechDetector{
		cfg:          cfg,
		threshMeanSq: math.Pow(10, cfg.ThresholdDBFS/10) * (32768.0 * 32768.0),
	}
}

// Speaking reports whether the detector is currently in the speech state.
func (d *SpeechDetector) Speaking() bool { return d.speaking }

// Feed processes one frame of duration dur captured at offset at.
// It returns an edge when the frame confirms a state change.
func (d *SpeechDetector) Feed(frame []int16, at, dur time.Duration) (SpeechEdge, bool) {
	var sum uint64
	active := false
	if len(frame) > 0 {
		sum = sumSquares(frame)
		active = float64(sum) >= d.threshMeanSq*float64(len(frame))
	}
	if active != d.speaking {
		if d.run == 0 {
			d.runStart = at
		}
		d.run += dur
	} else {
		d.run = 0
	}

	need := d.cfg.MinSpeech
	if d.speaking {
		need = d.cfg.MinSilence
	}
	if d.run == 0 || d.run < max(need, dur) {
		return SpeechEdge{}, false
	}
	d.speaking = !d.speaking
	d.run = 0
	return SpeechEdge{Start: d.speaking, At: d.runStart, LevelDBFS: dbfsFromSumSq(sum, len(frame))}, true
}
