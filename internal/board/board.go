package board

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/aaronmyatt/tarp/internal/assert"
)

const (
	// maxSceneBytes bounds a scene file. A board is shapes and notes around
	// terminals; tens of megabytes means something has gone wrong.
	maxSceneBytes = 32 << 20
	// maxSessionNameLen bounds a session name before encoding.
	maxSessionNameLen = 200
	// boardDirPerm / boardFilePerm keep boards owner-only, like recordings.
	boardDirPerm  = 0o700
	boardFilePerm = 0o600
)

// ErrNoBoard means the session has no saved scene yet.
var ErrNoBoard = errors.New("board: no scene for session")

// ErrBadScene means the payload is not a usable Excalidraw scene.
var ErrBadScene = errors.New("board: not an excalidraw scene")

// ErrBadSession means a session name cannot be turned into a filename.
var ErrBadSession = errors.New("board: invalid session name")

// Store owns <data-dir>/boards/ — one .excalidraw file per session (design
// §6). Scenes are plain JSON on disk: git-diffable, openable in vanilla
// Excalidraw, and inspectable with jq. The store treats a scene as opaque
// JSON except when baking, so Excalidraw's schema stays Excalidraw's problem.
//
// Concurrency: safe from any goroutine. Writes are atomic (temp + rename), so
// a reader either sees the previous scene or the next one, never a torn file.
type Store struct {
	dir string
}

// Open prepares <dir>/boards/, creating it if needed.
func Open(dir string) (*Store, error) {
	assert.Always(dir != "", "board store requires a data directory")
	boards := filepath.Join(dir, "boards")
	if err := os.MkdirAll(boards, boardDirPerm); err != nil {
		return nil, fmt.Errorf("board: create boards dir: %w", err)
	}
	return &Store{dir: boards}, nil
}

// Load returns the session's scene, or ErrNoBoard if it has none.
func (s *Store) Load(session string) ([]byte, error) {
	assert.Always(s.dir != "", "store knows its boards dir")
	path, err := s.Path(session)
	if err != nil {
		return nil, err
	}
	//nolint:gosec // G304: path is boards/<encoded session>, built by Path
	scene, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %q", ErrNoBoard, session)
	}
	if err != nil {
		return nil, fmt.Errorf("board: read scene: %w", err)
	}
	assert.Alwaysf(len(scene) <= maxSceneBytes, "scene on disk is %d bytes", len(scene))
	return scene, nil
}

// Save writes the session's scene atomically: a temp file in the same
// directory, then rename — which is atomic within a filesystem, so an
// interrupted autosave can never truncate yesterday's board.
// Ref: https://man7.org/linux/man-pages/man2/rename.2.html
func (s *Store) Save(session string, scene []byte) error {
	assert.Always(s.dir != "", "store knows its boards dir")
	if err := validateScene(scene); err != nil {
		return err
	}
	path, err := s.Path(session)
	if err != nil {
		return err
	}
	// CreateTemp in the destination directory keeps the rename on one
	// filesystem. Ref: https://pkg.go.dev/os#CreateTemp
	tmp, err := os.CreateTemp(s.dir, ".tarp-board-*")
	if err != nil {
		return fmt.Errorf("board: create temp: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }() // no-op once the rename succeeds

	if err := writeAndSync(tmp, scene); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, boardFilePerm); err != nil {
		return fmt.Errorf("board: chmod temp: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("board: rename scene: %w", err)
	}
	return nil
}

// writeAndSync writes the scene and fsyncs before the caller renames, so the
// bytes are durable before they become the visible board.
func writeAndSync(f *os.File, scene []byte) error {
	assert.Always(f != nil, "writeAndSync requires an open file")
	assert.Always(len(scene) > 0, "refusing to write an empty scene")
	if _, err := f.Write(scene); err != nil {
		_ = f.Close()
		return fmt.Errorf("board: write scene: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("board: sync scene: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("board: close scene: %w", err)
	}
	return nil
}

// Path returns the on-disk path for a session's scene. Unsafe bytes are
// percent-encoded rather than rejected, so a session called "my project"
// still gets a board — and nothing can escape the boards directory.
func (s *Store) Path(session string) (string, error) {
	assert.Always(s.dir != "", "store knows its boards dir")
	name, err := encodeSession(session)
	if err != nil {
		return "", err
	}
	path := filepath.Join(s.dir, name+".excalidraw")
	assert.Always(filepath.Dir(path) == s.dir, "scene path must stay in the boards dir")
	return path, nil
}

// encodeSession maps a session name to a safe filename component: bytes
// outside [A-Za-z0-9._-] become %XX. The dot-only names are rejected
// outright, since "." and ".." would encode to themselves.
func encodeSession(session string) (string, error) {
	if session == "" || len(session) > maxSessionNameLen {
		return "", fmt.Errorf("%w: must be 1..%d bytes", ErrBadSession, maxSessionNameLen)
	}
	if session == "." || session == ".." {
		return "", fmt.Errorf("%w: %q", ErrBadSession, session)
	}
	const hexDigits = "0123456789ABCDEF"
	out := make([]byte, 0, len(session))
	for i := range len(session) { // bounded by maxSessionNameLen (checked above)
		c := session[i]
		safe := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
		if safe {
			out = append(out, c)
			continue
		}
		out = append(out, '%', hexDigits[c>>4], hexDigits[c&0x0f])
	}
	return string(out), nil
}

// validateScene checks the payload is a plausible Excalidraw scene: JSON, an
// object, with an elements array. Deliberately shallow — the frontend owns
// the schema, and a stricter check here would break on Excalidraw upgrades.
func validateScene(scene []byte) error {
	if len(scene) == 0 || len(scene) > maxSceneBytes {
		return fmt.Errorf("%w: must be 1..%d bytes", ErrBadScene, maxSceneBytes)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(scene, &doc); err != nil {
		return fmt.Errorf("%w: %w", ErrBadScene, err)
	}
	raw, ok := doc["elements"]
	if !ok {
		return fmt.Errorf("%w: no elements array", ErrBadScene)
	}
	var elements []json.RawMessage
	if err := json.Unmarshal(raw, &elements); err != nil {
		return fmt.Errorf("%w: elements is not an array: %w", ErrBadScene, err)
	}
	return nil
}
