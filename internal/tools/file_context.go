package tools

import (
	"context"
	"crypto/sha256"
	"encoding"
	"path/filepath"
	"sync"
	"sync/atomic"
)

const (
	fileContextMaxFiles = 128
	fileContextMaxReads = 512
	fileContextKeyLimit = 4096
)

type fileContextKey struct{}

type fileContext struct {
	active    atomic.Bool
	mu        sync.Mutex
	revision  uint64
	files     map[string]*trackedFile
	fileOrder []string
	reads     map[string]FileContextRead
	readOrder []string
}

type trackedFile struct {
	expected   fileVersion
	at         uint64
	recoveryAt uint64
}

type fileVersion struct {
	digest [sha256.Size]byte
	state  []byte
}

func hashFileVersion(data []byte) fileVersion {
	hash, ok := sha256.New().(fileHasher)
	if !ok {
		return fileVersion{digest: sha256.Sum256(data)}
	}
	_, _ = hash.Write(data)
	return saveFileVersion(hash)
}

func saveFileVersion(hash fileHasher) fileVersion {
	var version fileVersion
	copy(version.digest[:], hash.Sum(nil))
	version.state, _ = hash.MarshalBinary() // sha256 state is always serializable.
	return version
}

type fileHasher interface {
	Write([]byte) (int, error)
	Sum([]byte) []byte
	encoding.BinaryMarshaler
	encoding.BinaryUnmarshaler
}

func (version fileVersion) append(text string) fileVersion {
	hash, ok := sha256.New().(fileHasher)
	if !ok || hash.UnmarshalBinary(version.state) != nil {
		return fileVersion{}
	}
	_, _ = hash.Write([]byte(text))
	return saveFileVersion(hash)
}

// FileContextRead binds an executed stock read to its canonical file and exact
// pre-projection receipt text. It retains digests and bounded metadata.
type FileContextRead struct {
	Path          string
	WholeText     bool
	ForceFull     bool
	file          *trackedFile
	version       fileVersion
	at            uint64
	receiptDigest [sha256.Size]byte
	presentation  [sha256.Size]byte
	hasProjection bool
}

// MatchesReceipt verifies that the read's exact output survived the pipeline.
func (read FileContextRead) MatchesReceipt(content string) bool {
	return sha256.Sum256([]byte(content)) == read.receiptDigest
}

// MatchesPresentation verifies a notice generated from this observed read in
// the current scope. Provider runtime flags alone do not attest a notice.
func (read FileContextRead) MatchesPresentation(content string) bool {
	return read.hasProjection && sha256.Sum256([]byte(content)) == read.presentation
}

// RecordFileContextPresentation associates a generated notice with a stock
// read observation. The live observation may have been evicted or invalidated
// while the request view was being constructed.
func RecordFileContextPresentation(ctx context.Context, id string, read FileContextRead, notice string) {
	state := fileContextFrom(ctx)
	if state == nil {
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if current, ok := state.reads[id]; ok && current.file == read.file && current.at == read.at {
		current.presentation = sha256.Sum256([]byte(notice))
		current.hasProjection = true
		state.reads[id] = current
	}
}

// WithFileContextRun clears the inherited file context and creates an
// independent scope for this run, including a delegated child run.
func WithFileContextRun(ctx context.Context) context.Context {
	return context.WithValue(ctx, fileContextKey{}, &fileContext{})
}

func fileContextFrom(ctx context.Context) *fileContext {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(fileContextKey{}).(*fileContext)
	return state
}

// FileContextReadsAvailable reports whether this run has stock read observations.
func FileContextReadsAvailable(ctx context.Context) bool {
	state := fileContextFrom(ctx)
	return state != nil && state.active.Load()
}

func fileContextPath(path string) string {
	absolute, err := filepath.Abs(path)
	if err != nil || len(absolute) > fileContextKeyLimit {
		return ""
	}
	canonical := resolveSymlinks(absolute)
	if len(canonical) > fileContextKeyLimit {
		return ""
	}
	return canonical
}

func recordFileContextRead(ctx context.Context, id, path string, data []byte, output string, wholeText, forceFull bool) {
	state := fileContextFrom(ctx)
	if state == nil || path == "" || id == "" || len(id) > fileContextKeyLimit {
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.files == nil {
		state.files = make(map[string]*trackedFile)
		state.reads = make(map[string]FileContextRead)
	}
	if _, reused := state.reads[id]; reused {
		// A reused provider call ID cannot correlate either invocation once
		// compaction removes one of their receipts.
		state.reads[id] = FileContextRead{}
		return
	}
	file := state.files[path]
	if file == nil {
		if len(state.fileOrder) == fileContextMaxFiles {
			delete(state.files, state.fileOrder[0])
			state.fileOrder[0] = ""
			state.fileOrder = state.fileOrder[1:]
		}
		file = &trackedFile{}
		state.files[path] = file
		state.fileOrder = append(state.fileOrder, path)
	}
	if len(state.readOrder) == fileContextMaxReads {
		delete(state.reads, state.readOrder[0])
		state.readOrder[0] = ""
		state.readOrder = state.readOrder[1:]
	}
	state.revision++
	state.readOrder = append(state.readOrder, id)
	state.reads[id] = FileContextRead{
		Path: path, WholeText: wholeText, ForceFull: forceFull || file.recoveryAt != 0,
		file: file, version: hashFileVersion(data), at: state.revision, receiptDigest: sha256.Sum256([]byte(output)),
	}
	state.active.Store(true)
}

// FileContextReadFor returns a live observation from the current scoped run.
func FileContextReadFor(ctx context.Context, id string) (FileContextRead, bool) {
	state := fileContextFrom(ctx)
	if state == nil {
		return FileContextRead{}, false
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	read, ok := state.reads[id]
	return read, ok && read.file != nil && state.files[read.Path] == read.file
}

// AcceptFileContextRead advances the expected edit version after a successful
// model request carried this exact read observation.
func AcceptFileContextRead(ctx context.Context, read FileContextRead) {
	state := fileContextFrom(ctx)
	if state == nil || read.file == nil {
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if file := state.files[read.Path]; file == read.file && read.at > file.at {
		file.at, file.expected = read.at, read.version
		if read.at > file.recoveryAt {
			file.recoveryAt = 0
		}
	}
}

func markFileContextFailure(ctx context.Context, path string) {
	state := fileContextFrom(ctx)
	if state == nil || path == "" {
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if file := state.files[path]; file != nil {
		state.revision++
		file.recoveryAt = state.revision
	}
}

func checkFileContextEdit(ctx context.Context, path string, data []byte) error {
	state := fileContextFrom(ctx)
	if state == nil || path == "" {
		return nil
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	file := state.files[path]
	if file == nil || file.expected.state == nil || sha256.Sum256(data) == file.expected.digest {
		return nil
	}
	return &EditConflictError{Path: path, Reason: "source differs from the last observed version; read the current file before editing"}
}

func recordFileContextMutation(ctx context.Context, path, content string, appendToExisting bool) {
	state := fileContextFrom(ctx)
	if state == nil || path == "" {
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	file := state.files[path]
	if file == nil {
		return
	}
	if appendToExisting {
		if file.expected.state != nil {
			file.expected = file.expected.append(content)
		}
	} else {
		file.expected = hashFileVersion([]byte(content))
	}
	state.revision++
	file.at = state.revision
}
