package auth

import (
	"crypto/subtle"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// authFileCheckInterval is how often, at most, a request checks whether the
// file changed. It matches the config watcher's poll interval.
const authFileCheckInterval = 2 * time.Second

// hookAuthFile allows a request whose API key is listed in a YAML file of
// roles and keys, with that key's grants. The file is re-read when it
// changes, so keys can be added and revoked without a config reload.
//
// It is checked on the request path rather than by a watcher goroutine:
// hooks have no Close, and a config reload builds a new chain, so a goroutine
// would outlive its hook.
type hookAuthFile struct {
	path     string
	log      Logger
	interval time.Duration
	now      func() time.Time

	// mu is held by the one request checking the file; the others carry on
	// with the current state.
	mu        sync.Mutex
	nextCheck atomic.Int64 // UnixNano
	state     atomic.Pointer[authFileState]
}

// authFileState is one read of the file. When err is set the file is missing
// or invalid, and every key is refused until it is fixed: keeping the last
// good keys would keep a key the operator just revoked.
type authFileState struct {
	info    os.FileInfo // nil when the file couldn't be opened
	entries []authFileEntry
	err     error
}

func newHookAuthFile(s config.AuthHookSettings, log Logger) (authorizer, error) {
	settings := s.(*config.AuthAuthFileSettings)
	h := &hookAuthFile{
		path:     settings.Path,
		log:      log,
		interval: authFileCheckInterval,
		now:      time.Now,
	}
	st := readAuthFile(h.path)
	if st.err != nil {
		return nil, st.err
	}
	log.Infof("loaded %d keys from %s", len(st.entries), h.path)
	h.state.Store(st)
	h.nextCheck.Store(h.now().Add(h.interval).UnixNano())
	return h, nil
}

func (h *hookAuthFile) Auth(r *http.Request, id *Identity) (Decision, error) {
	key, src := swaputil.ExtractAPIKeyWithSource(r)
	if key == "" {
		return Pass, nil
	}
	st := h.current()
	if st.err != nil {
		h.log.Debugf("refusing key: %v", st.err)
		return Deny, nil
	}
	match := -1
	for i := range st.entries {
		// Compare against every key so the time taken doesn't reveal which
		// one, or how much of one, matched.
		if subtle.ConstantTimeCompare([]byte(key), st.entries[i].key) == 1 {
			match = i
		}
	}
	if match < 0 {
		return Deny, nil
	}
	e := st.entries[match]
	id.SetCredential(credentialFrom(src))
	id.SetSubject(e.name)
	for _, g := range e.grants {
		id.Grants().Set(g)
	}
	return Allow, nil
}

// current returns the file's state, re-reading the file when the check
// interval has passed and it changed or was invalid. A broken file is
// re-read on every check, so a file caught half written recovers on its own.
func (h *hookAuthFile) current() *authFileState {
	now := h.now().UnixNano()
	if now < h.nextCheck.Load() || !h.mu.TryLock() {
		return h.state.Load()
	}
	defer h.mu.Unlock()
	prev := h.state.Load()
	if now < h.nextCheck.Load() {
		return prev
	}
	h.nextCheck.Store(now + int64(h.interval))

	if prev.err == nil {
		if info, err := os.Stat(h.path); err == nil && sameFileVersion(prev.info, info) {
			return prev
		}
	}

	next := readAuthFile(h.path)
	h.state.Store(next)
	switch {
	case next.err == nil:
		h.log.Infof("reloaded %d keys from %s", len(next.entries), h.path)
	case prev.err == nil || prev.err.Error() != next.err.Error():
		h.log.Warnf("refusing every key until the file is fixed: %v", next.err)
	}
	return next
}

// readAuthFile reads and parses the file. The FileInfo comes from the open
// file, so it describes the content that was read.
func readAuthFile(path string) *authFileState {
	f, err := os.Open(path)
	if err != nil {
		return &authFileState{err: fmt.Errorf("auth file: %w", err)}
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return &authFileState{err: fmt.Errorf("auth file: %w", err)}
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return &authFileState{info: info, err: fmt.Errorf("auth file: %w", err)}
	}
	entries, err := parseAuthFile(data)
	if err != nil {
		return &authFileState{info: info, err: fmt.Errorf("auth file %s: %w", path, err)}
	}
	return &authFileState{info: info, entries: entries}
}

// sameFileVersion reports whether b is the same file as a, unchanged. A
// replaced file (an editor's rename, a Kubernetes ConfigMap update) is a
// different file even if its size and time match.
func sameFileVersion(a, b os.FileInfo) bool {
	return a != nil && b != nil && os.SameFile(a, b) &&
		a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}
