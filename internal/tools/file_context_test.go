package tools

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFileContextMetadataIsBoundedAndReusedIDsAreUntrusted(t *testing.T) {
	ctx := WithFileContextRun(t.Context())
	const path = "/scope/source.go"
	content := []byte("small test source")
	recordFileContextRead(ctx, "reused", path, content, string(content), true, false)
	_, ok := FileContextReadFor(ctx, "reused")
	require.True(t, ok)
	recordFileContextRead(ctx, "reused", "/scope/other.go", content, string(content), true, false)
	_, ok = FileContextReadFor(ctx, "reused")
	require.False(t, ok)

	for index := 0; index < 2*fileContextMaxReads; index++ {
		path := fmt.Sprintf("/scope/source-%d.go", index)
		id := fmt.Sprintf("call-%d", index)
		recordFileContextRead(ctx, id, path, content, string(content), true, false)
	}
	state := fileContextFrom(ctx)
	require.Len(t, state.files, fileContextMaxFiles)
	require.Len(t, state.reads, fileContextMaxReads)
	_, ok = FileContextReadFor(ctx, "call-0")
	require.False(t, ok)
	tooLong := strings.Repeat("x", fileContextKeyLimit+1)
	recordFileContextRead(ctx, tooLong, path, content, string(content), true, false)
	_, ok = FileContextReadFor(ctx, tooLong)
	require.False(t, ok)
}
