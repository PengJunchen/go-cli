package tools

import (
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

type stalledBashDrain struct {
	reads int
}

func (r *stalledBashDrain) Read(p []byte) (int, error) {
	r.reads++
	switch {
	case r.reads == 1:
		// A delimiter before the error leaves the error pending inside bufio.
		return copy(p, "turn output\n"), os.ErrClosed
	case r.reads <= 200:
		return 0, nil
	default:
		return 0, io.EOF
	}
}

func TestReadPipeTruncationDoesNotTreatStalledDrainAsEOF(t *testing.T) {
	reader := &stalledBashDrain{}
	capture := newStreamingBashOutputCapture(4)
	drained, err := readPipe(reader, "stdout", nil, "stalled-drain", capture)

	require.ErrorIs(t, err, os.ErrClosed)
	require.ErrorIs(t, err, io.ErrNoProgress)
	require.False(t, drained)
	output, truncated := capture.output()
	require.True(t, truncated)
	require.Equal(t, "turn"+streamingBashTruncatedMarker, output)
}
