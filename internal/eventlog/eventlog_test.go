package eventlog

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

func TestEventLogGap(t *testing.T) {
	l := New(4)
	for range 10 {
		l.Append(&sipstage.MediaUnderrun{})
	}
	l.Close()
	var got []sipstage.Event
	for e := range l.Subscribe(context.Background(), 2) {
		got = append(got, e)
	}
	require.Len(t, got, 5)
	gap := got[0].(*sipstage.EventsGap)
	assert.Equal(t, uint64(3), gap.From)
	assert.Equal(t, uint64(6), gap.To)
	assert.Equal(t, uint64(7), got[1].Header().Seq)
	assert.Equal(t, uint64(10), got[4].Header().Seq)
}

func TestEventLogResume(t *testing.T) {
	l := New(16)
	for range 5 {
		l.Append(&sipstage.MediaUnderrun{})
	}
	l.Close()
	var seqs []uint64
	for e := range l.Subscribe(context.Background(), 3) {
		seqs = append(seqs, e.Header().Seq)
	}
	assert.Equal(t, []uint64{4, 5}, seqs)
}

func TestEventLogKeepsMirroredSeqs(t *testing.T) {
	l := New(16)
	for _, seq := range []uint64{3, 4, 9} {
		l.Append(&sipstage.MediaUnderrun{EventHeader: sipstage.EventHeader{Seq: seq}})
	}
	l.Append(&sipstage.MediaUnderrun{}) // no seq: continues after the last
	l.Close()
	var seqs []uint64
	for e := range l.Subscribe(context.Background(), 0) {
		seqs = append(seqs, e.Header().Seq)
	}
	assert.Equal(t, []uint64{3, 4, 9, 10}, seqs)
}
